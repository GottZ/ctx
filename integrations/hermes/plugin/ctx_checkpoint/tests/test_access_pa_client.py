"""P-A (design 02 §4.5, §7.3): the client narrows every call, checks the server's echo, proves a
binding by raw ``whoami`` answers and fetches base blocks with one multi-id ``get``. Red on S1:
``CtxClient`` keeps the narrowing but sends nothing, ``whoami_raw``/``evaluate``/``get_blocks`` are
stubs. Real ``CtxClient`` against the fake ctx server (``fakes/ctx_server.py``)."""

from __future__ import annotations

import time

import pytest
from fakes.access_host import load_plugin, plugin_module

pytestmark = pytest.mark.access_cluster("P-A")

_PKG = load_plugin("ctx_checkpoint_access_pa")
_client = plugin_module(_PKG, "memory.client")
_nar = plugin_module(_PKG, "memory.narrowing")
CtxClient, CtxApiError = _client.CtxClient, _client.CtxApiError
Narrowing, Expect = _nar.Narrowing, _nar.Expect

K, M, B = "t:d111-k", "t:d111-members", "t:d222-k"
LABEL = "hermes:discord:111:members"
MEMBER_KEY = "ctx_member_111"
OPS_KEY = "ctx_ops"


@pytest.fixture(autouse=True)
def _fresh_proofs():
    _nar.reset_proofs()
    yield
    _nar.reset_proofs()


def _keys(fake, *, narrowing="optional"):
    fake.add_key(
        secret=MEMBER_KEY, tenant="t", home=M, allowed=(K,), scope_narrowing=narrowing, label=LABEL, role="member"
    )
    fake.add_key(secret=OPS_KEY, tenant="t", home="t:d111-ops", allowed=(K, M, B), write_scopes=(K,), role="admin")


def _expect(**overrides):
    values = {
        "narrowing": Narrowing(read=(K,)),
        "strict": True,
        "tenant": "t",
        "label": LABEL,
        "env_names": ("CTX_KEY_111_MEMBERS",),
        "platform_toolsets": ("web",),
        "scope_id": "111",
        "write": M,
    }
    values.update(overrides)
    return Expect(**values)


def _raws(fake, secret=MEMBER_KEY, read=(K,), write=""):
    return fake.whoami_answer(secret, read, write), fake.whoami_answer(secret)


def _baseline_ok(fake):
    narrowed, unnarrowed = _raws(fake)
    result = _nar.evaluate(narrowed, unnarrowed, _expect())
    assert result.ok, f"a key that fits the restricted layout proves the binding: {result}"
    return narrowed, unnarrowed


# -- headers and echo ---------------------------------------------------------------------------


def test_narrowed_client_sends_read_scopes_on_search_store_get_and_type_list(fake_ctx):
    _keys(fake_ctx)
    block = fake_ctx.add_block(K, "rules", "be kind")
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K, M), write=M))
    client.search("rules")
    client.store("reference", "note", "text")
    client.get_block(block)
    client.query_types("rules", ["knowledge"], limit=3)
    seen = fake_ctx.requests()
    assert {(r.path, r.action) for r in seen} >= {
        ("/api/search", ""),
        ("/api/store", ""),
        ("/api/manage", "get"),
        ("/api/manage", "type-list"),
    }
    assert all(r.read_header == f"{K},{M}" for r in seen), [(r.path, r.read_header) for r in seen]
    assert all(r.write_header == M for r in seen), [(r.path, r.write_header) for r in seen]


@pytest.mark.parametrize("fault", ["echo_missing", "echo_wrong"])
def test_answer_without_the_right_echo_is_narrowing_lost(fake_ctx, fault):
    _keys(fake_ctx)
    setattr(fake_ctx, fault, True)
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    with pytest.raises(CtxApiError) as caught:
        client.search("rules")
    assert caught.value.code == "narrowing_lost"


@pytest.mark.s1_green
def test_client_without_narrowing_sends_no_narrowing_header(fake_ctx):
    """Guard: a client built without ``narrowing`` stays as 0.19.1 (no header, no echo check)."""
    _keys(fake_ctx)
    fake_ctx.echo_missing = True
    CtxClient(fake_ctx.url, OPS_KEY, timeout=5).search("rules")
    assert [r.read_header for r in fake_ctx.requests()] == [None]


# -- proof: raw whoami answers, rules evaluated per binding --------------------------------------


def test_whoami_raw_returns_the_narrowed_and_the_unnarrowed_answer(fake_ctx):
    _keys(fake_ctx, narrowing="required")
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    narrowed = _nar.whoami_raw(client, narrowed=True, budget_s=3)
    unnarrowed = _nar.whoami_raw(client, narrowed=False, budget_s=3)
    assert narrowed.get("narrowed") == {"read": [K], "write": ""}
    assert unnarrowed.get("narrowed") is None
    assert unnarrowed.get("home_scope") == M
    assert fake_ctx.count("/api/whoami", narrowed=True) == 1
    assert fake_ctx.count("/api/whoami", narrowed=False) == 1


def test_server_without_narrowed_in_whoami_fails_e5(fake_ctx):
    _keys(fake_ctx, narrowing="required")
    _baseline_ok(fake_ctx)
    fake_ctx.without_c1 = True
    narrowed, unnarrowed = _raws(fake_ctx)
    result = _nar.evaluate(narrowed, unnarrowed, _expect())
    assert not result.ok and "E5" in result.failed


def test_other_narrowed_list_fails_e5(fake_ctx):
    _keys(fake_ctx, narrowing="required")
    _baseline_ok(fake_ctx)
    narrowed, unnarrowed = _raws(fake_ctx, read=(K, M))
    result = _nar.evaluate(narrowed, unnarrowed, _expect())
    assert not result.ok and "E5" in result.failed


@pytest.mark.parametrize(
    ("change", "rule"),
    [
        ("grant", "E3"),
        ("write_not_home", "E3"),
        ("admin", "E2"),
        ("role", "E2"),
        ("optional", "E2"),
        ("tenant", "E2"),
        ("label", "E4"),
        ("toolset", "E7"),
    ],
)
def test_strict_expectation_names_the_broken_rule(fake_ctx, change, rule):
    _keys(fake_ctx, narrowing="required")
    narrowed, unnarrowed = _baseline_ok(fake_ctx)
    unnarrowed = dict(unnarrowed)
    expect = _expect()
    if change == "grant":
        unnarrowed["read_scopes"] = [*unnarrowed["read_scopes"], "u:shared"]
    elif change == "write_not_home":
        expect = _expect(write="t:d111-mods")
    elif change == "admin":
        unnarrowed["admin"] = True
    elif change == "role":
        unnarrowed["role"] = "admin"
    elif change == "optional":
        unnarrowed["scope_narrowing"] = "optional"
    elif change == "tenant":
        expect = _expect(tenant="other")
    elif change == "label":
        expect = _expect(label="hermes:discord:111:mods")
    elif change == "toolset":
        expect = _expect(env_names=("CTX_KEY_111_MEMBERS", "CTX_KEY_222_MEMBERS"), platform_toolsets=("web", "file"))
    result = _nar.evaluate(narrowed, unnarrowed, expect)
    assert not result.ok
    assert rule in result.failed, result
    assert rule in result.detail and MEMBER_KEY not in str(result.detail)


def test_other_label_within_the_proof_ttl_is_off(fake_ctx):
    """BP-21: the remembered answers are raw; a second binding with the same key and scopes but
    another label is evaluated anew and fails E4."""
    _keys(fake_ctx, narrowing="required")
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    first = _nar.evaluate(
        _nar.whoami_raw(client, narrowed=True, budget_s=3),
        _nar.whoami_raw(client, narrowed=False, budget_s=3),
        _expect(),
    )
    assert first.ok, first
    second = _nar.evaluate(
        _nar.whoami_raw(client, narrowed=True, budget_s=3),
        _nar.whoami_raw(client, narrowed=False, budget_s=3),
        _expect(label="hermes:discord:111:other-profile"),
    )
    assert fake_ctx.count("/api/whoami") == 2, "the second binding reads the remembered answers"
    assert not second.ok and "E4" in second.failed


def test_failed_proof_is_remembered_15_s_then_asked_again(fake_ctx, monkeypatch):
    _keys(fake_ctx, narrowing="required")
    fake_ctx.throttle["/api/whoami"] = 2  # the first answer and its one retry are 429
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    clock = [time.monotonic()]
    monkeypatch.setattr(time, "monotonic", lambda: clock[0])
    with pytest.raises(CtxApiError):
        _nar.whoami_raw(client, narrowed=True, budget_s=3)
    asked = fake_ctx.count("/api/whoami")
    with pytest.raises(CtxApiError):
        _nar.whoami_raw(client, narrowed=True, budget_s=3)
    assert fake_ctx.count("/api/whoami") == asked, "a failure is remembered"
    clock[0] += _nar.PROOF_TTL_FAILED_S + 1
    assert _nar.whoami_raw(client, narrowed=True, budget_s=3).get("narrowed") == {"read": [K], "write": ""}
    assert fake_ctx.count("/api/whoami") == asked + 1


def test_proof_holds_its_budget(fake_ctx):
    _keys(fake_ctx, narrowing="required")
    fake_ctx.latency["/api/whoami"] = 4.0
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=10, narrowing=Narrowing(read=(K,)))
    started = time.monotonic()
    with pytest.raises(CtxApiError):
        _nar.whoami_raw(client, narrowed=True, budget_s=1.0)
    assert time.monotonic() - started < 2.0


def test_expected_label_and_its_hash_past_100_characters():
    assert _nar.expected_label("discord", "111", "members") == LABEL
    long_profile = "p" * 120
    label = _nar.expected_label("discord", "111", long_profile)
    assert len(label) <= _nar.LABEL_MAX
    assert label.startswith("hermes:discord:111:#") and len(label.rsplit("#", 1)[1]) == 16


# -- multi-id get (C-4) and its fallback ---------------------------------------------------------


def test_get_blocks_is_one_request_with_ids(fake_ctx):
    _keys(fake_ctx)
    first = fake_ctx.add_block(K, "one", "1")
    second = fake_ctx.add_block(K, "two", "2")
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    blocks = client.get_blocks([second, "missing-id", first])
    assert [b.get("id") for b in blocks] == [second, "missing-id", first]
    assert blocks[1].get("code") == "not_found" and "error" in blocks[1]
    assert fake_ctx.count("/api/manage", "get") == 1


def test_get_blocks_falls_back_to_one_get_per_id_on_400(fake_ctx):
    _keys(fake_ctx)
    fake_ctx.without_c4 = True
    ids = [fake_ctx.add_block(K, f"b{i}", str(i)) for i in range(3)]
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    blocks = client.get_blocks(ids)
    assert [b.get("title") for b in blocks] == ["b0", "b1", "b2"]
    assert fake_ctx.count("/api/manage", "get") == 1 + len(ids)
