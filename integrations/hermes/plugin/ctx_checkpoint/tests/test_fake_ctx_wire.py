"""The fake ctx server answers as the Go server of axis 02 answers (``feat/access-binding-server``,
``788319cd``): status, body keys, ``code`` and the narrowing echo, for every form the plugin reads or a
test leans on. The place in ``go/internal/handler/`` is named per test (``go:<file>:<line>``). Plugin
tests run against this fake only; a fake that answers otherwise than ctx proves the plugin against a
server that does not exist."""

from __future__ import annotations

import json
import re
import urllib.error
import urllib.request

import pytest

K, M = "t:d111-k", "t:d111-members"
MEMBER = "ctx_member_wire_secret"
ADMIN = "ctx_admin_wire_secret"


def _call(fake, method, path, body=None, *, key=MEMBER, read=None, write=None):
    headers = {"X-Context-Key": key, "Content-Type": "application/json"}
    if read is not None:
        headers["X-Context-Read-Scopes"] = read
    if write is not None:
        headers["X-Context-Write-Scope"] = write
    data = json.dumps(body).encode() if body is not None else None
    request = urllib.request.Request(fake.url + path, data=data, headers=headers, method=method)  # noqa: S310
    try:
        with urllib.request.urlopen(request, timeout=5) as answer:  # noqa: S310 - 127.0.0.1
            return answer.status, json.loads(answer.read()), answer.headers
    except urllib.error.HTTPError as exc:
        return exc.code, json.loads(exc.read()), exc.headers


@pytest.fixture
def fake(fake_ctx):
    fake_ctx.add_key(secret=MEMBER, tenant="t", home=M, allowed=(K,), scope_narrowing="required", label="m")
    fake_ctx.add_key(secret=ADMIN, tenant="t", home="t:main", role="admin")
    return fake_ctx


# -- C-1/C-2 -----------------------------------------------------------------------------------------


def test_an_unknown_key_is_401_without_code(fake):
    """go:middleware.go:504-512, :683-697."""
    status, body, headers = _call(fake, "GET", "/api/whoami", key="nobody")
    assert (status, body) == (401, {"error": "unauthorized"}) and headers.get("WWW-Authenticate")


def test_whoami_sends_narrowed_null_and_the_fields_of_the_server(fake):
    """go:whoami.go:21-95, :85 (``narrowed`` has no omitempty)."""
    _status, body, _headers = _call(fake, "GET", "/api/whoami")
    assert "narrowed" in body and body["narrowed"] is None
    for name in ("tenant_id", "api_key_id", "principal_id", "tenant_display_name", "capabilities"):
        assert name in body
    _status, narrowed, headers = _call(fake, "GET", "/api/whoami", read=K)
    assert narrowed["narrowed"] == {"read": [K], "write": ""} and headers["X-Context-Narrowed"] == f"{K};"
    assert narrowed["api_key_id"] == body["api_key_id"], "the same key in both answers"


def test_write_scopes_follow_writable_block_scopes(fake):
    """go:context_store.go:442-462: home, shared when allowed, the write scopes that are allowed or home."""
    fake.add_key(secret="ctx_w", tenant="t", home="t:a", allowed=("shared", "t:b"), write_scopes=("t:b", "t:c"))
    _status, body, _headers = _call(fake, "GET", "/api/whoami", key="ctx_w")
    assert body["write_scopes"] == ["t:a", "shared", "t:b"]


@pytest.mark.parametrize(
    ("headers", "status", "code"),
    [
        ({"write": K}, 400, "scope_narrowing_invalid"),
        ({"read": ",".join(f"t:s{i}" for i in range(9))}, 400, "scope_narrowing_invalid"),
        ({"read": f"{K},{K}"}, 400, "scope_narrowing_invalid"),
        ({"read": "t:other"}, 403, "scope_denied"),
        ({"read": K, "write": K}, 403, "scope_denied"),
    ],
)
def test_refusals_of_the_narrowing_carry_a_code_and_no_echo(fake, headers, status, code):
    """go:narrowing.go:75-163: every refusal of narrowAuth goes through writeJSONReject, before the echo."""
    got, body, answer_headers = _call(fake, "POST", "/api/search", {"query": "x"}, **headers)
    assert (got, body["code"]) == (status, code) and "X-Context-Narrowed" not in answer_headers


def test_a_required_key_refuses_unnarrowed_but_whoami(fake):
    """go:narrowing.go:77-85."""
    status, body, _headers = _call(fake, "POST", "/api/search", {"query": "x"})
    assert (status, body["code"]) == (403, "scope_narrowing_required")
    assert _call(fake, "GET", "/api/whoami")[0] == 200


def test_a_handler_refusal_of_a_narrowed_request_carries_the_echo(fake):
    """go:middleware.go:702-707: the echo is set before the handler runs."""
    status, body, headers = _call(fake, "POST", "/api/store", {"title": "t", "content": "c"}, read=K)
    assert (status, body["code"], headers["X-Context-Narrowed"]) == (403, "scope_denied", f"{K};")
    status, body, headers = _call(fake, "POST", "/api/manage", {"action": "update"}, read=K)
    assert (status, body["code"], headers["X-Context-Narrowed"]) == (403, "scope_narrowing_route", f"{K};")


@pytest.mark.parametrize(("path", "code"), [("/api/search", None), ("/api/store", "rate_limit")])
def test_a_429_carries_the_echo_and_a_code_only_on_writes(fake, path, code):
    """go:ratelimit.go:42-47 (reads, no code), go:stage_gates.go:92-139 (writes, rate_limit)."""
    fake.throttle[path] = 1
    status, body, headers = _call(fake, "POST", path, {"title": "t", "content": "c"}, read=M, write=M)
    assert (status, body.get("code"), headers["X-Context-Narrowed"]) == (429, code, f"{M};{M}")


def test_the_decoded_action_is_the_last_spelling(fake):
    """go:manage_table.go:433-450: JSON keys match ``action`` in any case, the last one wins."""
    status, body, _headers = _call(fake, "POST", "/api/manage", {"action": "get", "ACTION": "purge"}, read=K)
    assert (status, body["code"]) == (403, "scope_narrowing_route")


def test_an_unknown_action_is_400_without_code(fake):
    """go:manage_table.go:452-459."""
    assert _call(fake, "POST", "/api/manage", {"action": "nope"}, key=ADMIN)[:2] == (
        400,
        {"success": False, "error": "Unknown action"},
    )


def test_store_answers_success_and_judges_the_scope_of_the_body(fake):
    """go:context_store.go:487-501."""
    status, body, _headers = _call(fake, "POST", "/api/store", {"title": "t", "content": "c"}, read=M, write=M)
    assert status == 200 and body["success"] is True and body["block"]["scope"] == M
    status, body, _headers = _call(
        fake, "POST", "/api/store", {"title": "t", "content": "c", "scope": K}, read=f"{M},{K}", write=M
    )
    assert (status, body["code"]) == (403, "scope_denied")


# -- C-4 ---------------------------------------------------------------------------------------------


def test_get_with_ids_answers_entries_with_the_codes_of_the_server(fake):
    """go:get_ids.go:34-59, :112-135: not_found, invalid_id (prefix < 8), ambiguous_id (+ matches)."""
    one = fake.add_block(K, "A", "a", block_id="aaaaaaaa-0000-4000-8000-000000000001")
    fake.add_block(K, "B", "b", block_id="aaaaaaaa-0000-4000-8000-000000000002")
    asked = [one.upper(), "aaaaaaaa-0000", "aaaa", "bbbbbbbb-0000-4000-8000-000000000009", "AAAAAAAA-0000-4000"]
    status, body, _headers = _call(fake, "POST", "/api/manage", {"action": "get", "ids": asked}, read=K)
    assert status == 200 and body["action"] == "get" and body["success"] is True
    found, ambiguous, short, missing, upper_prefix = body["blocks"]
    assert upper_prefix["code"] == "not_found", "a prefix outside [0-9a-f-] matches nothing (block_id_text.go:66-73)"
    assert found["id"] == one and {"created_at", "updated_at", "scope"} <= set(found)
    assert (ambiguous["code"], len(ambiguous["matches"])) == ("ambiguous_id", 2)
    assert short["code"] == "invalid_id" and short["id"] == "aaaa"
    assert missing == {"id": asked[3], "code": "not_found", "error": "Block not found"}


@pytest.mark.parametrize(
    "body",
    [
        {"action": "get", "ids": ["x" * 36], "id": "y" * 36},
        {"action": "get", "ids": []},
        {"action": "get", "ids": ["a"] * 17},
        {"action": "get", "ids": [None]},
        {"action": "get", "ids": ["x" * 36], "include_archived": True},
    ],
)
def test_get_with_ids_refuses_what_the_server_refuses(fake, body):
    """go:get_ids.go:40-46, :90-102."""
    status, answer, _headers = _call(fake, "POST", "/api/manage", body, read=K)
    assert (status, answer["code"]) == (400, "invalid_body")


def test_ids_null_reads_the_single_id(fake):
    """go:get_ids.go:61-76: ``ids: null`` counts as not sent."""
    block = fake.add_block(K, "A", "a")
    status, body, _headers = _call(fake, "POST", "/api/manage", {"action": "get", "id": block, "ids": None}, read=K)
    assert status == 200 and body["block"]["id"] == block and "graph_visible" in body


def test_a_server_without_c4_ignores_ids(fake):
    """``bcf686a5``: ``manageRequest`` has no ``ids``; ``ids`` alone is a missing ``id``, without a code."""
    fake.without_c4 = True
    block = fake.add_block(K, "A", "a")
    assert _call(fake, "POST", "/api/manage", {"action": "get", "ids": [block]}, read=K)[:2] == (
        400,
        {"success": False, "error": "Missing required field: id"},
    )
    status, body, _headers = _call(fake, "POST", "/api/manage", {"action": "get", "id": block, "ids": [block]}, read=K)
    assert status == 200 and body["block"]["id"] == block


# -- C-3 ---------------------------------------------------------------------------------------------


def _keyset(fake, data, key=ADMIN, **extra):
    return _call(fake, "POST", "/api/manage", {"action": "keyset-provision", "data": data, **extra}, key=key)[:2]


def _spec(**overrides):
    spec = {"label": "hermes:discord:111:members", "home_scope": "d111-members", "allowed_scopes": ["d111-k"]}
    spec.update(overrides)
    return spec


def test_keyset_mints_required_hex_keys_by_default(fake):
    """go:keyset_provision.go:50-54, :199-202; go:store/api_keys.go:159-165."""
    status, body = _keyset(fake, {"scopes": ["d111-k", "d111-members"], "keys": [_spec(write_scopes=[])]})
    assert status == 200
    (key,) = body["keys"]
    assert key["scope_narrowing"] == "required" and re.fullmatch(r"[0-9a-f]{64}", key["api_key"])
    assert key["home_scope"] == "t:d111-members" and key["allowed_scopes"] == ["t:d111-k"]


@pytest.mark.parametrize(
    ("data", "extra", "status"),
    [
        ({"keys": [_spec()], "extra": 1}, {}, 400),
        ({"keys": [{**_spec(), "Replace": True}]}, {}, 400),
        ({"keys": [_spec()]}, {"id": "x"}, 400),
        ({}, {}, 400),
        ({"scopes": ["t:full"]}, {}, 400),
        ({"scopes": ["a", "a"]}, {}, 400),
        ({"keys": [_spec(), _spec()]}, {}, 400),
        ({"keys": [_spec(scope_narrowing="maybe")]}, {}, 400),
        ({"scopes": ["d111-k", "d111-members"], "keys": [_spec(write_scopes=["d111-x"])]}, {}, 403),
        ({"scopes": ["d111-k", "d111-members"], "keys": [_spec(allowed_scopes=["other:k"])]}, {}, 403),
        ({"tenant_id": "x", "scopes": ["a"]}, {}, 403),
    ],
)
def test_keyset_refusals_carry_no_code_and_write_nothing(fake, data, extra, status):
    """go:keyset_provision.go:32-202, go:store/keyset.go:64-75; go:errcode.go:17-27 (no code)."""
    before = len(fake.keys)
    got, body = _keyset(fake, data, **extra)
    assert got == status and "code" not in body and body["success"] is False
    assert len(fake.keys) == before


def test_keyset_write_scopes_outside_allowed_or_home_is_400(fake):
    """go:store/api_keys.go:147-154 (checked at the insert, after the tenant's scopes)."""
    fake.add_scope("t:d111-x")
    status, body = _keyset(fake, {"scopes": ["d111-k", "d111-members"], "keys": [_spec(write_scopes=["d111-x"])]})
    assert status == 400 and "write_scope not in allowed_scopes" in body["error"] and "code" not in body


def test_keyset_for_a_member_key_is_403_admin_key_required(fake):
    """go:manage_table.go:254, :394-397."""
    fake.add_key(secret="ctx_plain_member", tenant="t", home="t:x")
    assert _keyset(fake, {"scopes": ["a"]}, key="ctx_plain_member") == (
        403,
        {"success": False, "error": "admin key required"},
    )


def test_keyset_quota_is_429_with_limit_count_and_requested(fake):
    """go:keyset_provision.go:250-262, go:store/keyset.go:344-360: count after the replacements. A set
    whose label an active key carries is refused before the quota (409, keysetLabelsTakenTx)."""
    fake.add_key(secret="ctx_old", tenant="t", home="t:d111-members", label="hermes:discord:111:members")
    fake.max_keys = 3  # member, admin, old
    status, body = _keyset(fake, {"scopes": ["d111-k", "d111-members"], "keys": [_spec(label="hermes:discord:111:x")]})
    assert (status, body["limit"], body["count"], body["requested"]) == (429, 3, 3, 1) and "code" not in body
    status, body = _keyset(fake, {"scopes": ["d111-k", "d111-members"], "keys": [_spec()]})
    assert (status, body["labels"]) == (409, ["hermes:discord:111:members"]) and "code" not in body
    status, body = _keyset(fake, {"scopes": ["d111-k", "d111-members"], "keys": [_spec(replace_label=True)]})
    assert status == 200, "the replaced key does not count"
    assert not fake.keys["ctx_old"].active
    fake.max_scopes = len(fake.tenant_scopes("t"))
    status, body = _keyset(fake, {"scopes": ["d111-new"]})
    assert (status, body["error"], body["requested"]) == (429, "tenant scope quota exceeded", 1)


def test_keyset_replace_label_spares_a_key_that_is_no_member_key(fake):
    """go:store/keyset.go:70-75, :311-342."""
    fake.add_key(secret="ctx_owner", tenant="t", home="t:main", role="owner", label="hermes:discord:111:members")
    status, _body = _keyset(fake, {"scopes": ["d111-k", "d111-members"], "keys": [_spec(replace_label=True)]})
    assert status == 409 and fake.keys["ctx_owner"].active
