"""P-D beyond the S1 tests (design 02 §4.4, §7.3 row P-D; S1 contract §5): a cached text is given only
to the expectation a proof passed for (a hit sends nothing), the render cache keeps its lifetime and its least recently
used entries, the budget stays under the core's hook timeout, the work runs on the hook's own pool
(not the loop's default executor), a transient failure in the per-id fallback or a transient entry
of the multi-id get gives no partial text, and the fields' values reach the text only through their
forms. Driven through the core's dispatcher form against the fake ctx server, as the S1 tests are."""

from __future__ import annotations

import asyncio
import concurrent.futures
import threading
import time

import pytest
from fakes import access_host as ah
from fakes import pd_extra

pytestmark = pytest.mark.access_cluster("P-D")

_PKG = ah.load_plugin("ctx_checkpoint_access_pd_rules")
bb = ah.plugin_module(_PKG, "memory.base_blocks")
_nar = ah.plugin_module(_PKG, "memory.narrowing")

K, M, OPS = "t:d111-k", "t:d111-members", "t:d111-ops"
MEMBER_KEY = "ctx_member_111_secret_value"
OPS_KEY = "ctx_operator_111_secret_value"
OPS_TWIN_KEY = "ctx_operator_twin_secret_value"
LABEL = "hermes:discord:111:members"
# A restricted profile has a saved toolset list for its platform (the core's R2); E7 needs it.
BASE_CONFIG = "platform_toolsets:\n  discord: [web]\n"


@pytest.fixture
def world(fake_ctx, monkeypatch, _isolated_hermes_home):
    bb.reset_state()
    _nar.reset_proofs()
    (_isolated_hermes_home / "config.yaml").write_text(BASE_CONFIG, encoding="utf-8")
    fake_ctx.add_key(
        secret=MEMBER_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label=LABEL, role="member"
    )
    fake_ctx.add_key(secret=OPS_KEY, tenant="t", home=OPS, allowed=(K, M), label="ops", role="member")
    fake_ctx.add_key(secret=OPS_TWIN_KEY, tenant="t", home=OPS, allowed=(K, M), label="ops-twin", role="member")
    ids = {
        "one": fake_ctx.add_block(K, "House rules", "Be kind to each other."),
        "two": fake_ctx.add_block(K, "FAQ", "Ask in #help."),
        "member_note": fake_ctx.add_block(M, "Member chatter", "said by a member"),
        "ops_note": fake_ctx.add_block(OPS, "Ops log", "written by an operator"),
    }
    host = ah.install(
        monkeypatch,
        v8=True,
        secrets={
            "CTX_BASE_URL": fake_ctx.url,
            "CTX_KEY_111_MEMBERS": MEMBER_KEY,
            "CTX_KEY_222_MEMBERS": MEMBER_KEY,
            "CTX_KEY_111_OPS": OPS_KEY,
            "CTX_KEY_111_TWIN": OPS_TWIN_KEY,
            "CTX_BASE_URL_111": fake_ctx.url,
        },
    )
    yield fake_ctx, host, ids, _isolated_hermes_home
    bb.reset_state()
    _nar.reset_proofs()


def _member(ids, *names, **extra):
    own = {"key": "CTX_KEY_111_MEMBERS", "tenant": "t", "read": [K], "write": M}
    own["base_blocks"] = [ids.get(n, n) for n in names]
    own.update(extra)
    return {"ctx_checkpoint": own}


def _ops(ids, *names, key="CTX_KEY_111_OPS", **extra):
    own = {"key": key}
    own["base_blocks"] = [ids.get(n, n) for n in names]
    own.update(extra)
    return {"ctx_checkpoint": own}


def _call(fields, *, timeout=30.0, **overrides):
    kwargs = ah.hook_kwargs(fields=fields, **overrides)
    return asyncio.run(ah.ainvoke_hook_callback(bb.on_access_group_fields, timeout=timeout, **kwargs))


def _prompt(outcome):
    assert outcome.answered, f"the hook failed: {outcome.error!r}"
    assert isinstance(outcome.result, dict) and isinstance(outcome.result.get("prompt"), str), outcome.result
    return outcome.result["prompt"]


def _gets(fake):
    return fake.count("/api/manage", "get")


def _config(home, text):
    (home / "config.yaml").write_text(BASE_CONFIG + text, encoding="utf-8")


# -- the render cache: one entry per proven expectation ---------------------------------------------


def test_a_cache_hit_sends_no_request(world):
    fake, _host, ids, _home = world
    first = _prompt(_call(_member(ids, "one")))
    fake.reset_counters()
    _nar.reset_proofs()  # even with no proof remembered: the entry is the proven expectation
    assert _prompt(_call(_member(ids, "one"))) == first
    assert fake.count() == 0


def test_a_cached_text_is_given_only_to_the_expectation_it_was_proven_for(world):
    fake, _host, ids, _home = world
    assert "House rules" in _prompt(_call(_member(ids, "one")))
    assert _gets(fake) == 1
    # The same key value under another server's variable: same URL, key, read, write and blocks,
    # so the same text would be cached for it, but the key is labelled for server 111 (E4).
    other_server = _member(ids, "one", key="CTX_KEY_222_MEMBERS")
    outcome = _call(other_server, scope_id="222")
    assert outcome.answered and outcome.result is None
    # Another serving profile of the same server: the label names the profile (E4).
    outcome = _call(_member(ids, "one"), profile="mods")
    assert outcome.answered and outcome.result is None
    # An unrestricted group that expects another tenant (E2).
    outcome = _call(_ops(ids, "one", tenant="x", read=[K]), restricted=False)
    assert outcome.answered and outcome.result is None
    assert _gets(fake) == 1, "no refused call fetched"


def test_a_cached_text_is_not_given_to_another_tenant_expectation(world):
    fake, _host, ids, _home = world
    assert "House rules" in _prompt(_call(_ops(ids, "one", tenant="t", read=[K]), restricted=False))
    outcome = _call(_ops(ids, "one", tenant="x", read=[K]), restricted=False)  # only the tenant differs
    assert outcome.answered and outcome.result is None
    assert _gets(fake) == 1


def test_the_text_never_depends_on_the_sender_or_the_session(world):
    fake, _host, ids, _home = world
    first = _prompt(_call(_member(ids, "one", "two"), user_id="1", session_key="agent:main:discord:group:111:1"))
    second = _prompt(_call(_member(ids, "one", "two"), user_id="2", session_key="agent:main:discord:group:111:2"))
    assert first == second and _gets(fake) == 1


def test_two_keys_never_share_a_text(world):
    fake, _host, ids, _home = world
    leaked = fake.add_block(K, "Pasted", f"twin key {OPS_TWIN_KEY} and ops key {OPS_KEY}")
    one = _prompt(_call(_ops(ids, leaked, read=[K]), restricted=False))
    twin = _prompt(_call(_ops(ids, leaked, key="CTX_KEY_111_TWIN", read=[K]), restricted=False))
    assert OPS_KEY not in one and OPS_TWIN_KEY not in twin
    assert _gets(fake) == 2


def test_another_field_state_is_another_text(world):
    fake, _host, ids, _home = world
    long_text = "x" * 600
    block = fake.add_block(K, "Long", long_text)
    full = _prompt(_call(_member(ids, block)))
    short = _prompt(_call(_member(ids, block, base_max_chars=300)))
    assert long_text in full and len(short) <= 300 and short.endswith(bb.TRUNCATED_MARK)
    in_order = _prompt(_call(_member(ids, "one", "two")))
    swapped_order = _prompt(_call(_member(ids, "two", "one")))
    assert in_order.index("### House rules") < in_order.index("### FAQ")
    assert swapped_order.index("### FAQ") < swapped_order.index("### House rules")
    assert _gets(fake) == 4


def test_a_narrower_read_is_another_text(world):
    _fake, _host, ids, _home = world
    wide = _prompt(_call(_ops(ids, "one", "member_note", read=[K, M]), restricted=False))
    narrow = _prompt(_call(_ops(ids, "one", "member_note", read=[K]), restricted=False))
    assert "said by a member" in wide and "said by a member" not in narrow


def test_another_ctx_server_is_another_text(world):
    from fakes.ctx_server import FakeCtx

    _fake, host, ids, _home = world
    other = FakeCtx().start()
    try:
        other.add_key(
            secret=MEMBER_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label=LABEL, role="member"
        )
        other.add_block(K, "House rules", "the other server's rules", block_id=ids["one"])
        first = _prompt(_call(_member(ids, "one")))
        host.secrets.set_base({"CTX_BASE_URL": other.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY})
        second = _prompt(_call(_member(ids, "one")))
    finally:
        other.stop()
    assert "Be kind to each other." in first and "the other server's rules" in second


def test_a_fetch_past_its_deadline_is_not_joined(world, monkeypatch):
    _fake, _host, ids, _home = world
    stale: concurrent.futures.Future = concurrent.futures.Future()  # outlived its call, never ends

    class Inflight(dict):
        def get(self, key, default=None):
            return super().get(key) or (stale, 0.0)

    monkeypatch.setattr(bb, "_INFLIGHT", Inflight())
    assert "House rules" in _prompt(_call(_member(ids, "one")))


def test_render_cache_lives_base_cache_s(world, monkeypatch):
    fake, _host, ids, _home = world
    clock = [1_000.0]
    monkeypatch.setattr(bb, "_now", lambda: clock[0])
    _prompt(_call(_member(ids, "one")))
    clock[0] += 899
    _prompt(_call(_member(ids, "one")))
    assert _gets(fake) == 1, "within base_cache_s (900) the text is cached"
    clock[0] += 2
    _prompt(_call(_member(ids, "one")))
    assert _gets(fake) == 2, "after base_cache_s it is fetched again"


def test_render_cache_keeps_the_least_recently_used_base_cache_entries(world):
    fake, _host, ids, home = world
    _config(home, "memory:\n  ctx_checkpoint:\n    base_cache_entries: 64\n")
    for rev in range(64):
        _prompt(_call(_member(ids, "one", base_rev=rev)))
    assert _gets(fake) == 64
    _prompt(_call(_member(ids, "one", base_rev=0)))  # used again: now the most recent
    _prompt(_call(_member(ids, "one", base_rev=64)))  # the 65th entry evicts the least recent (1)
    assert _gets(fake) == 65
    _prompt(_call(_member(ids, "one", base_rev=0)))
    assert _gets(fake) == 65, "rev 0 was used last, it stays"
    _prompt(_call(_member(ids, "one", base_rev=1)))
    assert _gets(fake) == 66, "rev 1 was the least recently used, it left"


def test_a_failure_is_not_remembered_as_a_text(world, monkeypatch):
    fake, _host, ids, home = world
    _config(home, "memory:\n  ctx_checkpoint:\n    base_timeout_s: 1\n")
    fake.latency["manage:get"] = 3.0
    outcome = _call(_member(ids, "one"))
    assert not outcome.answered and isinstance(outcome.error, bb.BaseBlocksUnavailable)
    fake.latency.clear()
    assert "House rules" in _prompt(_call(_member(ids, "one")))


# -- whole or not at all ----------------------------------------------------------------------------


def test_a_transient_failure_in_the_per_id_fallback_is_unavailable(world):
    fake, _host, ids, _home = world
    fake.without_c4 = True
    pd_extra.throttle_single_gets(fake, 4)
    outcome = _call(_member(ids, "one", "two"))
    assert not outcome.answered and isinstance(outcome.error, bb.BaseBlocksUnavailable), outcome
    singles = [row for row in fake.requests("/api/manage") if row.action == "get" and "id" in row.body]
    assert singles, "the per-id fallback was reached"


@pytest.mark.parametrize("code", ["internal", "rate_limit", "something_new"])
def test_a_transient_or_unknown_entry_of_the_multi_id_get_is_unavailable(world, code):
    fake, _host, ids, _home = world
    pd_extra.entry_code(fake, ids["two"], code)
    outcome = _call(_member(ids, "one", "two"))
    assert not outcome.answered and isinstance(outcome.error, bb.BaseBlocksUnavailable), outcome


def test_a_missing_block_is_skipped_not_failed(world):
    fake, _host, ids, _home = world
    pd_extra.entry_code(fake, ids["two"], "not_found")
    text = _prompt(_call(_member(ids, "one", "two")))
    assert "House rules" in text and "FAQ" not in text


@pytest.mark.parametrize("scope", [None, ["t:d111-k"], ""])
def test_a_block_without_a_scope_of_the_read_set_is_refused(world, scope):
    fake, _host, ids, _home = world
    fake.leak_on_get = True
    odd = fake.add_block(K, "No scope", "where from?")
    fake.blocks[odd]["scope"] = scope
    text = _prompt(_call(_member(ids, "one", odd)))
    assert "House rules" in text and "where from?" not in text


def test_a_rule_failure_is_none_and_a_transient_proof_failure_is_unavailable(world):
    fake, host, ids, home = world
    host.secrets.set_base({"CTX_BASE_URL": fake.url, "CTX_KEY_111_MEMBERS": "ctx_unknown_key_value_000"})
    outcome = _call(_member(ids, "one"))
    assert outcome.answered and outcome.result is None and _gets(fake) == 0, "a refused key is no text, for good"
    _nar.reset_proofs()
    host.secrets.set_base({"CTX_BASE_URL": fake.url, "CTX_KEY_111_MEMBERS": MEMBER_KEY})
    _config(home, "memory:\n  ctx_checkpoint:\n    base_timeout_s: 1\n")
    fake.latency["/api/whoami"] = 3.0
    outcome = _call(_member(ids, "one"))
    assert not outcome.answered and isinstance(outcome.error, bb.BaseBlocksUnavailable), outcome
    assert _gets(fake) == 0


def test_e6_refuses_a_block_of_the_write_scope_even_when_read_names_it(world):
    _fake, _host, ids, _home = world
    # An unrestricted group may name its own write scope in 'read' (E1 forbids that for restricted
    # groups only): then the server gives the block, and E6 alone keeps the group's own text out.
    text = _prompt(_call(_ops(ids, "one", "ops_note", read=[K, OPS], write=OPS), restricted=False))
    assert "House rules" in text and "written by an operator" not in text


def test_a_transient_refusal_of_the_proof_is_unavailable_not_none(world):
    fake, _host, ids, _home = world
    fake.throttle["/api/whoami"] = 2  # 429, the client's one retry meets 429 again
    outcome = _call(_member(ids, "one"))
    assert not outcome.answered and isinstance(outcome.error, bb.BaseBlocksUnavailable), outcome
    assert _gets(fake) == 0


def test_a_secret_that_cannot_be_read_is_unavailable_not_none(world, monkeypatch):
    import agent.secret_scope as secret_scope

    fake, _host, ids, _home = world

    def unscoped(name, default=None):
        raise RuntimeError("no secret scope bound")

    monkeypatch.setattr(secret_scope, "get_secret", unscoped)
    outcome = _call(_member(ids, "one"))
    assert not outcome.answered and isinstance(outcome.error, bb.BaseBlocksUnavailable), outcome
    assert fake.count() == 0


# -- fields reach the text only through their forms ----------------------------------------------------


def test_a_base_url_field_that_is_not_https_reads_no_key_and_sends_nothing(world):
    fake, host, ids, _home = world
    host.secrets.reads.clear()
    outcome = _call(_member(ids, "one", base_url="CTX_BASE_URL_111"))
    assert outcome.answered and outcome.result is None
    assert host.secrets.reads["CTX_KEY_111_MEMBERS"] == 0 and fake.count() == 0


def test_the_title_is_redacted_too(world):
    fake, _host, ids, _home = world
    leaky = fake.add_block(K, f"title {MEMBER_KEY}", "body")
    text = _prompt(_call(_member(ids, leaky)))
    assert "body" in text and MEMBER_KEY not in text


def test_the_chains_redaction_rules_apply_to_base_blocks():
    block = bb.BaseBlock("1", "Notes", "the password: Tr0ub4dor-and-3 and Bearer abcdefghijklmnopqrstuvwxyz0123", K)
    out = bb.render([block], 4000)
    assert "Tr0ub4dor-and-3" not in out and "abcdefghijklmnopqrstuvwxyz0123" not in out


@pytest.mark.parametrize("pad", [1, 16])
def test_a_key_across_the_cut_leaves_no_piece_in_the_prompt(world, pad):
    fake, _host, ids, _home = world
    # Dense occurrences of the key (28 characters each): replacing them shortens the text by thousands
    # of characters. A cut at 8000 + 1024 before the replacement would leave a piece of the key at its
    # edge (7 characters after a pad of 1, 20 after 16), and the shortening would pull it into the
    # prompt; a piece under 8 characters is not even one the cut-piece masking knows.
    dense = fake.add_block(K, "Dense", "p" * pad + (MEMBER_KEY + " ") * 700)
    text = _prompt(_call(_member(ids, dense, base_max_chars=8000)))
    assert MEMBER_KEY[:7] not in text


def test_a_cut_the_redaction_shortened_still_ends_with_the_mark(monkeypatch):
    monkeypatch.setattr(bb._cp, "redact_text", lambda text, secret=(): text[: len(text) // 4])
    out = bb.render([bb.BaseBlock("1", "Long", "a" * 20_000, K)], 8000)
    assert out.endswith(bb.TRUNCATED_MARK) and len(out) <= 8000


def test_an_unrestricted_group_without_read_reads_its_keys_set_without_its_write_scope(world):
    fake, _host, ids, _home = world
    text = _prompt(_call(_ops(ids, "one", "member_note", "ops_note"), restricted=False))
    assert "House rules" in text and "said by a member" in text and "written by an operator" not in text
    narrowed = [row.read_header for row in fake.requests("/api/manage") if row.action == "get"]
    assert narrowed == [f"{K},{M}"]


def test_an_unrestricted_key_that_reads_more_than_eight_scopes_without_read_is_none(world):
    fake, host, ids, _home = world
    wide = "ctx_wide_operator_secret_value"
    fake.add_key(secret=wide, tenant="t", home=OPS, allowed=tuple(f"t:s{i}" for i in range(9)), label="wide")
    host.secrets.set_base({"CTX_BASE_URL": fake.url, "CTX_KEY_111_WIDE": wide})
    outcome = _call(_ops(ids, "one", key="CTX_KEY_111_WIDE"), restricted=False)
    assert outcome.answered and outcome.result is None and _gets(fake) == 0
    assert fake.count("/api/whoami", narrowed=True) == 0, "no narrowing past 8 scopes is sent"


def test_a_foreign_key_that_appears_next_to_file_tools_ends_a_cached_text(world):
    _fake, _host, ids, home = world
    (home / "config.yaml").write_text("platform_toolsets:\n  discord:\n    - file\n", encoding="utf-8")
    (home / ".env").write_text("CTX_KEY_111_MEMBERS=x\n", encoding="utf-8")
    assert "House rules" in _prompt(_call(_member(ids, "one")))
    (home / ".env").write_text("CTX_KEY_111_MEMBERS=x\nCTX_KEY_222_MEMBERS=y\n", encoding="utf-8")
    outcome = _call(_member(ids, "one"))
    assert outcome.answered and outcome.result is None


def test_a_restricted_group_with_a_foreign_key_next_to_file_tools_is_none(world):
    fake, _host, ids, home = world
    (home / "config.yaml").write_text("platform_toolsets:\n  discord:\n    - file\n", encoding="utf-8")
    (home / ".env").write_text("CTX_KEY_111_MEMBERS=x\nCTX_KEY_222_MEMBERS=y\n", encoding="utf-8")
    outcome = _call(_member(ids, "one"))
    assert outcome.answered and outcome.result is None and _gets(fake) == 0
    (home / ".env").write_text("CTX_KEY_111_MEMBERS=x\n", encoding="utf-8")
    assert "House rules" in _prompt(_call(_member(ids, "one")))


def test_render_marks_a_cut_even_when_the_last_whole_block_leaves_no_room_for_the_mark():
    first = bb.BaseBlock("1", "A", "a" * 204, K)  # heading 40 + "\\n### A\\n" 7 + 204 = 251 of 256
    second = bb.BaseBlock("2", "B", "b", K)
    out = bb.render([first, second], 256)
    assert len(out) == 256 and out.endswith(bb.TRUNCATED_MARK) and "### B" not in out
    assert out == bb.render([first, second], 256)


def test_a_restricted_group_in_a_profile_without_a_saved_toolset_list_is_none(world):
    fake, _host, ids, home = world
    (home / "config.yaml").write_text("memory:\n  ctx_checkpoint:\n    base_timeout_s: 4\n", encoding="utf-8")
    outcome = _call(_member(ids, "one"))
    assert outcome.answered and outcome.result is None and _gets(fake) == 0


# -- the budget, the core's timeout and the hook's own pool ----------------------------------------------


def test_the_budget_stays_under_the_core_hook_timeout(world):
    fake, _host, ids, home = world
    _config(home, "plugins:\n  hook_callback_timeout: 2\n")
    fake.latency["manage:get"] = 5.0
    started = time.monotonic()
    outcome = _call(_member(ids, "one"), timeout=2.0)
    assert not outcome.answered and isinstance(outcome.error, bb.BaseBlocksUnavailable), (
        f"the core's own timeout ended the callback: {outcome.error!r}"
    )
    assert time.monotonic() - started < 1.6


def test_the_loops_default_executor_is_not_used(world):
    _fake, _host, ids, _home = world
    kwargs = ah.hook_kwargs(fields=_member(ids, "one"))

    async def main():
        loop = asyncio.get_running_loop()
        busy = concurrent.futures.ThreadPoolExecutor(max_workers=1)
        loop.set_default_executor(busy)
        release = threading.Event()
        blocker = loop.run_in_executor(None, release.wait)
        try:
            return await ah.ainvoke_hook_callback(bb.on_access_group_fields, **kwargs)
        finally:
            release.set()
            await blocker

    assert "House rules" in _prompt(asyncio.run(main()))


def test_under_a_restart_a_proven_call_fetches_before_later_proofs(world):
    # 40 groups at once on the default 4 workers, 0.25 s per request: their proofs alone take 5 s,
    # past the 4 s budget. A fetch queued behind every other proof would never run in time; the call
    # that proved its binding fetches at once, so the first calls get their text.
    fake, host, _ids, _home = world
    secrets = {"CTX_BASE_URL": fake.url}
    calls = []
    for n in range(40):
        sid = str(500 + n)
        secret = f"ctx_member_{sid}_secret_value"
        fake.add_key(
            secret=secret,
            tenant="t",
            home=f"t:d{sid}-members",
            allowed=(f"t:d{sid}-k",),
            scope_narrowing="required",
            label=f"hermes:discord:{sid}:members",
            role="member",
        )
        block = fake.add_block(f"t:d{sid}-k", f"Rules of {sid}", "be kind")
        secrets[f"CTX_KEY_{sid}_MEMBERS"] = secret
        own = {"key": f"CTX_KEY_{sid}_MEMBERS", "tenant": "t", "read": [f"t:d{sid}-k"], "write": f"t:d{sid}-members"}
        calls.append(ah.hook_kwargs(scope_id=sid, fields={"ctx_checkpoint": {**own, "base_blocks": [block]}}))
    host.secrets.set_base(secrets)
    fake.latency["/api/whoami"] = 0.25
    fake.latency["manage:get"] = 0.25

    async def main():
        return await asyncio.gather(*(ah.ainvoke_hook_callback(bb.on_access_group_fields, **kw) for kw in calls))

    outcomes = asyncio.run(main())
    assert sum(1 for outcome in outcomes if outcome.answered and outcome.result) >= 1
    assert all(outcome.answered or isinstance(outcome.error, bb.BaseBlocksUnavailable) for outcome in outcomes)


# -- registration ------------------------------------------------------------------------------------------


def test_register_without_v8_registers_no_hook(monkeypatch):
    host = ah.install(monkeypatch, v8=False)
    collector = host.collector()
    _PKG.register(collector)
    assert collector.called("register_hook") == 0 and collector.called("register_memory_provider") == 1


def test_a_failing_hook_registration_costs_neither_provider_nor_skill(monkeypatch):
    host = ah.install(monkeypatch, v8=True)
    collector = host.collector()

    def refuse(name, callback, **kwargs):
        raise RuntimeError("no hooks here")

    collector.register_hook = refuse
    _PKG.register(collector)
    assert collector.called("register_memory_provider") == 1 and collector.called("register_skill") == 1
