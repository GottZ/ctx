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


# -- S2 (P-A): the negative probes of design 02 §7.3 the S1 tests did not state --------------------


def test_reject_vocabulary_has_the_narrowing_codes():
    """The server's narrowing refusals are codes of the closed vocabulary: kept verbatim, never retried."""
    for code in ("scope_denied", "scope_narrowing_invalid", "scope_narrowing_route", "scope_narrowing_required"):
        assert code in _client.REJECT_CODES, code


@pytest.mark.s1_green
def test_client_without_narrowing_sends_the_headers_of_0_19_1(fake_ctx, monkeypatch):
    """Guard: without a narrowing every request carries exactly the three headers it carried before."""
    _keys(fake_ctx)
    sent = []
    original = _client._urlopen

    def spy(req, *, timeout):
        sent.append(sorted(name.lower() for name, _ in req.header_items()))
        return original(req, timeout=timeout)

    monkeypatch.setattr(_client, "_urlopen", spy)
    client = CtxClient(fake_ctx.url, OPS_KEY, timeout=5)
    client.search("rules")
    client.whoami()
    client.get_block("no-such-block")
    client.query("rules")
    assert len(sent) == 4
    assert all(names == ["accept", "content-type", "x-context-key"] for names in sent), sent


def test_after_narrowing_lost_the_client_sends_nothing_more(fake_ctx):
    """D3 §3.3: an answer without the right echo is an error and the client is off from then on."""
    _keys(fake_ctx)
    fake_ctx.echo_wrong = True
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    with pytest.raises(CtxApiError) as first:
        client.search("rules")
    assert first.value.code == "narrowing_lost"
    text = str(first.value)
    assert MEMBER_KEY not in text and "x;y" not in text, "the message names no key and no value it received"
    fake_ctx.echo_wrong = False
    asked = fake_ctx.count()
    for call in (lambda: client.search("rules"), client.whoami, lambda: client.get_blocks(["any-id"])):
        with pytest.raises(CtxApiError) as again:
            call()
        assert again.value.code == "narrowing_lost"
    assert fake_ctx.count() == asked, "nothing is sent once the narrowing was lost"


def test_a_refusal_keeps_its_own_code_and_is_not_a_lost_narrowing(fake_ctx):
    """Answers outside 2xx carry no echo (contract §5) and keep their own error; a 429 is retried."""
    _keys(fake_ctx)
    outside = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(B,)))
    with pytest.raises(CtxApiError) as caught:
        outside.search("plans")
    assert caught.value.code == "scope_denied" and caught.value.status == 403
    assert fake_ctx.requests()[-1].read_header == B
    fake_ctx.throttle["/api/search"] = 1
    inside = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    assert inside.search("rules").get("success") is True, "a 429 without echo is retried, not lost"


def test_a_narrowed_proof_needs_a_narrowed_client(fake_ctx):
    _keys(fake_ctx)
    with pytest.raises(ValueError):
        _nar.whoami_raw(CtxClient(fake_ctx.url, OPS_KEY, timeout=5), narrowed=True, budget_s=3)
    assert fake_ctx.count() == 0


def test_successful_proof_is_remembered_60_s_then_asked_again(fake_ctx, monkeypatch):
    _keys(fake_ctx, narrowing="required")
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    clock = [time.monotonic()]
    monkeypatch.setattr(time, "monotonic", lambda: clock[0])
    first = _nar.whoami_raw(client, narrowed=True, budget_s=3)
    clock[0] += _nar.PROOF_TTL_OK_S - 1
    assert _nar.whoami_raw(client, narrowed=True, budget_s=3) == first
    assert fake_ctx.count("/api/whoami") == 1, "a success is remembered"
    clock[0] += 2
    assert _nar.whoami_raw(client, narrowed=True, budget_s=3).get("narrowed") == {"read": [K], "write": ""}
    assert fake_ctx.count("/api/whoami") == 2, "after 60 s the server is asked again"


def test_the_proof_store_is_per_server_key_and_header_set(fake_ctx):
    from fakes.ctx_server import FakeCtx

    _keys(fake_ctx, narrowing="required")
    one = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    two = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K, M), write=M))
    assert _nar.whoami_raw(one, narrowed=True, budget_s=3).get("narrowed") == {"read": [K], "write": ""}
    assert _nar.whoami_raw(two, narrowed=True, budget_s=3).get("narrowed") == {"read": [K, M], "write": M}
    assert fake_ctx.count("/api/whoami", narrowed=True) == 2, "another header set asks the server itself"
    _nar.whoami_raw(one, narrowed=False, budget_s=3)
    _nar.whoami_raw(two, narrowed=False, budget_s=3)
    assert fake_ctx.count("/api/whoami", narrowed=False) == 1, "a key has one unnarrowed answer"
    ops = CtxClient(fake_ctx.url, OPS_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    assert _nar.whoami_raw(ops, narrowed=False, budget_s=3).get("home_scope") == "t:d111-ops"
    assert fake_ctx.count("/api/whoami", narrowed=False) == 2, "another key asks the server itself"
    other = FakeCtx().start()
    try:
        other.add_key(secret=MEMBER_KEY, tenant="u", home="u:x", allowed=(K,), scope_narrowing="required")
        there = CtxClient(other.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
        assert _nar.whoami_raw(there, narrowed=False, budget_s=3).get("tenant_slug") == "u"
        assert other.count("/api/whoami") == 1, "another server asks the server itself"
    finally:
        other.stop()


def test_narrowed_whoami_without_echo_is_lost_and_remembered(fake_ctx):
    _keys(fake_ctx, narrowing="required")
    fake_ctx.echo_missing = True
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    with pytest.raises(CtxApiError) as caught:
        _nar.whoami_raw(client, narrowed=True, budget_s=3)
    assert caught.value.code == "narrowing_lost"
    fake_ctx.echo_missing = False
    fresh = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    with pytest.raises(CtxApiError) as again:
        _nar.whoami_raw(fresh, narrowed=True, budget_s=3)
    assert again.value.code == "narrowing_lost", "the remembered failure keeps its code"
    assert fake_ctx.count("/api/whoami") == 1


def test_a_lost_client_leaves_the_proof_store_alone(fake_ctx):
    """A client that is off refuses locally; that refusal is no answer of the server and is not remembered."""
    _keys(fake_ctx, narrowing="required")
    fake_ctx.echo_missing = True
    lost = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    with pytest.raises(CtxApiError):
        lost.search("rules")
    fake_ctx.echo_missing = False
    with pytest.raises(CtxApiError) as caught:
        _nar.whoami_raw(lost, narrowed=False, budget_s=3)
    assert caught.value.code == "narrowing_lost"
    fresh = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    assert _nar.whoami_raw(fresh, narrowed=False, budget_s=3).get("home_scope") == M


def _unrestricted(**overrides):
    values = {
        "narrowing": Narrowing(read=(K,)),
        "strict": False,
        "tenant": None,
        "label": None,
        "env_names": ("CTX_KEY", "CTX_KEY_222_OPS"),
        "platform_toolsets": ("terminal", "file"),
        "scope_id": "111",
        "write": None,
    }
    values.update(overrides)
    return Expect(**values)


def test_an_unrestricted_binding_is_proven_by_the_narrowed_answer(fake_ctx):
    _keys(fake_ctx)
    narrowed = fake_ctx.whoami_answer(OPS_KEY, (K,), "")
    proven = _nar.evaluate(narrowed, None, _unrestricted())
    assert proven.ok, f"E2 to E4 in full and E7 are for restricted groups: {proven}"
    tenant = _nar.evaluate(narrowed, None, _unrestricted(tenant="other"))
    assert not tenant.ok and tenant.failed == ("E2",)
    key = fake_ctx.whoami_answer(OPS_KEY)
    assert _nar.evaluate(narrowed, key, _unrestricted()).ok
    beyond = _nar.evaluate(narrowed, dict(key, read_scopes=["t:d111-ops"]), _unrestricted())
    assert not beyond.ok and beyond.failed == ("E3",), "the read set lies within the key's"
    ops = "t:d111-ops"
    chain = fake_ctx.whoami_answer(OPS_KEY, (ops,), ops)
    assert _nar.evaluate(chain, None, _unrestricted(narrowing=Narrowing(read=(ops,), write=ops), write=ops)).ok
    store = fake_ctx.whoami_answer(OPS_KEY, (K,), K)
    not_home = _nar.evaluate(store, None, _unrestricted(narrowing=Narrowing(read=(K,), write=K), write=K))
    assert not not_home.ok and not_home.failed == ("E3",), "the chain's scope is the key's home"
    assert _nar.evaluate(store, None, _unrestricted(narrowing=Narrowing(read=(K,), write=K))).ok


@pytest.mark.parametrize(
    ("change", "rules"),
    [
        ("no_unnarrowed", ("E2", "E3", "E4")),
        ("unnarrowed_is_narrowed", ("E2", "E3", "E4")),
        ("write_set", ("E3",)),
        ("read_set_short", ("E3",)),
        ("confirm_writes", ("E3",)),
        ("no_write", ("E3",)),
        ("no_label", ("E4",)),
        ("tenant_between_answers", ("E2",)),
        ("no_tenant", ("E2",)),
        ("write_in_read", ("E3",)),
        ("narrowed_write", ("E5",)),
        ("admin_missing", ("E2",)),
        ("confirm_writes_missing", ("E3",)),
        ("write_scopes_missing", ("E3",)),
        ("other_key", ("E2", "E3", "E4")),
    ],
)
def test_strict_expectation_holds_on_every_part(fake_ctx, change, rules):
    _keys(fake_ctx, narrowing="required")
    narrowed, unnarrowed = _baseline_ok(fake_ctx)
    narrowed, unnarrowed = dict(narrowed), dict(unnarrowed)
    expect = _expect()
    if change == "no_unnarrowed":
        unnarrowed = None
    elif change == "unnarrowed_is_narrowed":
        unnarrowed = dict(narrowed)
    elif change == "write_set":
        unnarrowed["write_scopes"] = [M, K]
    elif change == "read_set_short":
        unnarrowed["read_scopes"] = [M]
    elif change == "confirm_writes":
        unnarrowed["confirm_writes"] = True
    elif change == "no_write":
        expect = _expect(write=None)
    elif change == "no_label":
        expect = _expect(label=None)
    elif change == "tenant_between_answers":
        narrowed["tenant_slug"] = "u"
    elif change == "no_tenant":
        expect = _expect(tenant=None)
    elif change == "write_in_read":
        narrowed = dict(fake_ctx.whoami_answer(MEMBER_KEY, (K, M), ""))
        expect = _expect(narrowing=Narrowing(read=(K, M)))
    elif change == "narrowed_write":
        narrowed["narrowed"] = {"read": [K], "write": M}
    elif change == "admin_missing":
        del unnarrowed["admin"]
    elif change == "confirm_writes_missing":
        del unnarrowed["confirm_writes"]
    elif change == "write_scopes_missing":
        del unnarrowed["write_scopes"]
    elif change == "other_key":
        narrowed["api_key_id"], unnarrowed["api_key_id"] = "key-a", "key-b"
    result = _nar.evaluate(narrowed, unnarrowed, expect)
    assert not result.ok
    assert result.failed == rules, result
    assert all(rule in result.detail for rule in rules)


@pytest.mark.parametrize(
    ("env_names", "toolsets", "ok"),
    [
        (("CTX_KEY_111_MEMBERS", "CTX_BASE_URL", "OPENAI_API_KEY"), ("web", "file", "terminal"), True),
        (("CTX_KEY_111_MEMBERS", "CTX_KEY_222_MEMBERS"), ("web",), True),
        (("CTX_KEY_111_MEMBERS", "CTX_KEY_222_MEMBERS"), ("web", "hermes-discord"), False),
        (("CTX_KEY_111_MEMBERS", "CTX_KEY_222_MEMBERS"), ("delegation",), False),
        (("CTX_KEY_111_MEMBERS", "CTX_KEY_222_MEMBERS"), ("debugging",), False),
        (("CTX_KEY_111_MEMBERS", "CTX_KEY"), ("terminal",), False),
        (("CTX_KEY_111_MEMBERS", "CTX_API_KEY"), ("code_execution",), False),
        (("CTX_KEY_111_MEMBERS", "CTX_KEY_1111_MEMBERS"), ("file",), False),
        (("CTX_KEY_111_MEMBERS", "CTX_KEY_111_MODS"), ("file",), False),
        (("CTX_KEY_111_MEMBERS", "CTX_KEY_111_MODS"), ("web",), True),
        (("CTX_KEY_1111_MEMBERS",), ("file",), False),
    ],
)
def test_e7_judges_foreign_ctx_keys_against_file_tools(fake_ctx, env_names, toolsets, ok):
    _keys(fake_ctx, narrowing="required")
    narrowed, unnarrowed = _raws(fake_ctx)
    result = _nar.evaluate(narrowed, unnarrowed, _expect(env_names=env_names, platform_toolsets=toolsets))
    assert result.ok is ok, result
    assert ok or result.failed == ("E7",)


def test_get_blocks_takes_at_most_16_ids_and_sends_nothing_for_none(fake_ctx):
    _keys(fake_ctx)
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    with pytest.raises(ValueError):
        client.get_blocks([f"id-{i}" for i in range(17)])
    assert client.get_blocks([]) == []
    assert fake_ctx.count() == 0


def test_get_blocks_fallback_lists_a_block_it_cannot_have_as_an_entry(fake_ctx):
    _keys(fake_ctx)
    fake_ctx.without_c4 = True
    there = fake_ctx.add_block(K, "one", "1")
    elsewhere = fake_ctx.add_block(B, "plans", "bravo secret")
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    blocks = client.get_blocks([there, "missing-id", elsewhere])
    assert [b.get("id") for b in blocks] == [there, "missing-id", elsewhere]
    assert blocks[0].get("title") == "one"
    assert blocks[1].get("code") == "not_found" and blocks[2].get("code") == "not_found"
    assert "bravo secret" not in str(blocks)


def test_get_blocks_raises_a_refused_narrowing_instead_of_falling_back(fake_ctx):
    """A 400 about the narrowing itself holds for every id: no fallback, no list of error entries."""
    _keys(fake_ctx)
    block = fake_ctx.add_block(K, "one", "1")
    doubled = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K, K)))
    with pytest.raises(CtxApiError) as caught:
        doubled.get_blocks([block])
    assert caught.value.code == "scope_narrowing_invalid"
    assert fake_ctx.count("/api/manage", "get") == 1


def test_get_blocks_never_returns_a_partial_list(fake_ctx):
    _keys(fake_ctx)
    ids = [fake_ctx.add_block(K, f"b{i}", str(i)) for i in range(3)]
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    fake_ctx.throttle["manage:get"] = 2
    with pytest.raises(CtxApiError):
        client.get_blocks(ids)
    fake_ctx.without_c4 = True
    fake_ctx.latency["manage:get"] = 0.3
    started = time.monotonic()
    with pytest.raises(CtxApiError):
        client.get_blocks(ids, timeout=0.8)
    assert time.monotonic() - started < 1.5, "the fallback holds the call's one bound"


def test_get_blocks_redacts_the_key_in_the_entries_of_blocks_it_cannot_have(fake_ctx, monkeypatch):
    """An entry's error text reaches status files and logs (P-D): the key never travels with it."""
    _keys(fake_ctx)
    monkeypatch.setattr(
        fake_ctx,
        "_get_one",
        lambda block_id, read_set: {"id": block_id, "code": "not_found", "error": f"no block for {MEMBER_KEY}"},
    )
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    blocks = client.get_blocks(["some-id"])
    assert blocks[0].get("code") == "not_found"
    assert MEMBER_KEY not in str(blocks)


@pytest.mark.parametrize("fault", ["reversed", "short"])
def test_get_blocks_refuses_an_answer_that_does_not_match_the_ids(fake_ctx, monkeypatch, fault):
    _keys(fake_ctx)
    ids = [fake_ctx.add_block(K, f"b{i}", str(i)) for i in range(2)]
    original = fake_ctx._manage

    def answer(key, action, body, read_set, echo):
        status, payload, echoed = original(key, action, body, read_set, echo)
        listed = payload.get("blocks")
        if isinstance(listed, list):
            payload = dict(payload, blocks=listed[::-1] if fault == "reversed" else listed[:-1])
        return status, payload, echoed

    monkeypatch.setattr(fake_ctx, "_manage", answer)
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    with pytest.raises(CtxApiError):
        client.get_blocks(ids)


def test_get_blocks_redacts_the_key_in_a_code_of_an_answer_without_blocks(fake_ctx, monkeypatch):
    _keys(fake_ctx)
    monkeypatch.setattr(
        fake_ctx,
        "_manage",
        lambda key, action, body, read_set, echo: (200, {"success": True, "code": MEMBER_KEY}, echo),
    )
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    with pytest.raises(CtxApiError) as caught:
        client.get_blocks(["some-id"])
    assert MEMBER_KEY not in str(caught.value) and MEMBER_KEY not in caught.value.code


# -- after the review: the proof of a restricted binding, the store under load, the echo's form ----


def test_a_restricted_group_is_proven_through_its_read_narrowing_and_each_client_by_its_echo(fake_ctx):
    """The strict proof needs the group's read set, which only the read narrowing carries; the write
    client proves its own narrowing next to it without the strict rules."""
    _keys(fake_ctx, narrowing="required")
    assert _nar.evaluate(*_raws(fake_ctx), _expect()).ok, "the group proof"
    writer = Narrowing(read=(M,), write=M)
    answer = fake_ctx.whoami_answer(MEMBER_KEY, (M,), M)
    assert _nar.evaluate(answer, None, _expect(narrowing=writer, strict=False, label=None)).ok, "the write client"
    misuse = _nar.evaluate(answer, fake_ctx.whoami_answer(MEMBER_KEY), _expect(narrowing=writer))
    assert not misuse.ok and "E3" in misuse.failed and "read narrowing" in misuse.detail["E3"]


def test_callers_that_miss_the_store_together_ask_once(fake_ctx):
    import threading

    _keys(fake_ctx, narrowing="required")
    fake_ctx.latency["/api/whoami"] = 0.3
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    answers = []
    threads = [
        threading.Thread(target=lambda: answers.append(_nar.whoami_raw(client, narrowed=True, budget_s=3)))
        for _ in range(5)
    ]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join(10)
    assert len(answers) == 5 and all(a.get("narrowed") == {"read": [K], "write": ""} for a in answers)
    assert fake_ctx.count("/api/whoami") == 1


def test_a_spent_budget_is_not_remembered(fake_ctx):
    _keys(fake_ctx, narrowing="required")
    client = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    with pytest.raises(CtxApiError):
        _nar.whoami_raw(client, narrowed=True, budget_s=0)
    assert fake_ctx.count() == 0
    assert _nar.whoami_raw(client, narrowed=True, budget_s=3).get("narrowed") == {"read": [K], "write": ""}


def test_a_refusal_of_the_client_itself_is_not_remembered(fake_ctx, monkeypatch):
    """Another thread may lose the narrowing between the check and the call: that refusal is local."""
    _keys(fake_ctx, narrowing="required")
    racing = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))

    def refuse(**_kwargs):
        raise racing.narrowing_lost_error()

    monkeypatch.setattr(racing, "whoami", refuse)
    with pytest.raises(CtxApiError) as caught:
        _nar.whoami_raw(racing, narrowed=False, budget_s=3)
    assert caught.value.code == "narrowing_lost"
    fresh = CtxClient(fake_ctx.url, MEMBER_KEY, timeout=5, narrowing=Narrowing(read=(K,)))
    assert _nar.whoami_raw(fresh, narrowed=False, budget_s=3).get("home_scope") == M


def test_the_echo_is_exactly_one_matching_header():
    import http.client
    import types

    def answer(*values):
        headers = http.client.HTTPMessage()
        for value in values:
            headers[_nar.HEADER_NARROWED] = value  # a second assignment adds a second header
        return types.SimpleNamespace(headers=headers)

    narrowing = Narrowing(read=(K, M), write=M)
    assert _client._echo_matches(answer(f"{K},{M};{M}"), narrowing)
    assert not _client._echo_matches(answer(f"{K},{M};{M}", f"{K},{M};{M}"), narrowing)
    assert not _client._echo_matches(answer(), narrowing)
    assert not _client._echo_matches(answer(f"{K};{M}"), narrowing)
