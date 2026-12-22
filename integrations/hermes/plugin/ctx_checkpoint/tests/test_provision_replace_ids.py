"""``access provision`` names the keys its set replaces and leaves its own reference on the key it makes
(``replace_ids`` and ``client_ref`` of ``keyset-provision``, ctx 5.103.57, migration 209): ctx then deactivates no
key the run did not verify, whatever another machine does meanwhile and however late a set arrives, and the
repeat finds the key of a run whose answer was lost without the audit trail. An older ctx refuses the two
fields before it makes anything; the run then sends what 0.21.1 sent, and says so."""

from __future__ import annotations

import pytest
import test_access_seam_provision_race as race
from fakes import access_host as ah

cli, LABEL, ADMIN_KEY = race.cli, race.LABEL, race.ADMIN_KEY
_provision, _home, _env, _labelled = race._provision, race._home, race._env, race._labelled
GROUP_SCOPE = "t:d33-members"  # d<111 in base 36>-members, as provision names it


@pytest.fixture
def ctx(fake_ctx, monkeypatch, tmp_path):
    fake_ctx.add_key(secret=ADMIN_KEY, tenant="t", home="t:main", role="admin")
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_ADMIN": ADMIN_KEY})
    monkeypatch.setenv("CTX_ADMIN", ADMIN_KEY)
    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "process-home"))
    return fake_ctx


@pytest.fixture
def older(ctx):
    ctx.without_replace_ids = True
    return ctx


def _active(fake):
    return [key for key in _labelled(fake) if key.active]


def _specs(fake):
    """The key of every set that was sent, also of one an older ctx refused for its fields."""
    sets = [r.body for r in fake.requests("/api/manage") if r.action == "keyset-provision"]
    return [body["data"]["keys"][0] for body in sets]


def _by_hand(fake):
    """A key of the label in the group's scope that somebody else makes (another machine, by hand)."""
    return fake.add_key(secret="ctx_made_by_hand_000001", tenant="t", home=GROUP_SCOPE, label=LABEL)


def _on_set(fake, *answers):
    """``answers[n](send)`` answers the n-th next key set in ctx's place; ``send()`` is ctx's own answer to it."""
    real, left = fake._answer, list(answers)

    def answer(method, path, action, *rest):
        if action != "keyset-provision" or not left:
            return real(method, path, action, *rest)
        sent_as = fake._request.id

        def send():
            fake._request.id = sent_as  # the id the request carried, also when ctx takes it later
            return real(method, path, action, *rest)

        return left.pop(0)(send)

    fake._answer = answer


def _twice(send):
    """Something between the client and ctx sends the request again; the client gets the second answer."""
    send()
    return send()


# -- what a run sends -------------------------------------------------------------------------------


def test_a_set_names_the_keys_it_replaces_and_the_run_that_made_it(ctx, tmp_path):
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (first,) = _active(ctx)
    assert _provision(home, "members", "--replace") == 0
    (second,) = _active(ctx)
    specs = _specs(ctx)
    assert [spec["replace_ids"] for spec in specs] == [[], [first.id]] and not any("replace_label" in s for s in specs)
    refs = [spec["client_ref"] for spec in specs]
    assert refs == [first.client_ref, second.client_ref] == [first.request_id, second.request_id]
    assert all(cli.REQUEST_ID.match(ref) for ref in refs) and refs[0] != refs[1]
    assert not first.active and _env(home) == f"CTX_KEY_111_MEMBERS={second.secret}\n"


# -- a key the check did not see stays (README: "Still open across machines" of 0.21.1) ----------------


def test_a_rotation_deactivates_no_key_made_since_its_check(ctx, tmp_path, monkeypatch, capsys):
    """The rotation passed its check and is about to send; a key of the label is made by hand on another machine."""
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (own,) = _active(ctx)
    gate = race._Gate(monkeypatch, "before")
    result = gate.start(lambda: _provision(home, "members", "--replace"))
    other = _by_hand(ctx)
    capsys.readouterr()
    gate.finish()
    out = capsys.readouterr().out
    assert result == [1] and own.active and other.active, "a key nobody verified was deactivated"
    assert other.id in out and own.id not in out and "nothing was created and no key replaced" in out, out
    assert _env(home) == f"CTX_KEY_111_MEMBERS={own.secret}\n" and cli._stopped_runs(str(home)) == {}


# -- a rotation ctx takes late (P801 L5) ----------------------------------------------------------------


@pytest.mark.parametrize("between", [(), ("a key made by hand is gone again",)], ids=["", "after a refusal"])
def test_a_rotation_ctx_takes_late_leaves_the_key_of_the_next_one(ctx, tmp_path, between):
    """Rotation 1 gets no answer and is still on its way when rotation 2 makes its key and writes the line."""
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    late = []

    def hold(send):
        late.append(send)
        return 504, {"error": "gateway timeout"}, None

    _on_set(ctx, hold)
    assert _provision(home, "members", "--replace") == 1
    if between:
        other = _by_hand(ctx)
        assert _provision(home, "members", "--replace") == 1
        other.active = False
    assert _provision(home, "members", "--replace") == 0
    (good,) = _active(ctx)
    status, answer, _echo = late[0]()
    assert (status, answer["labels"]) == (409, [LABEL])
    assert _active(ctx) == [good] and _env(home) == f"CTX_KEY_111_MEMBERS={good.secret}\n"


# -- a set that reaches ctx twice (P801 L4) -------------------------------------------------------------


@pytest.mark.parametrize("extra", [(), ("--replace",)], ids=["first run", "rotation"])
def test_a_set_that_reached_ctx_twice_is_the_run_s_own_and_the_repeat_replaces_it(
    ctx,
    tmp_path,
    capsys,
    extra,
):
    """ctx takes the first and refuses the second, its own 409, because of the key the first one made."""
    home = _home(tmp_path)
    if extra:
        assert _provision(home, "members") == 0
    _on_set(ctx, _twice)
    capsys.readouterr()
    assert _provision(home, "members", *extra) == 1
    out = capsys.readouterr().out
    (made,) = _active(ctx)
    assert "nothing was created" not in out and made.id in out and "Run the same command again" in out, out
    assert [note["id"] for note in cli._stopped_runs(str(home)).values()] == [made.id]
    assert _provision(home, "members", *extra) == 0
    (active,) = _active(ctx)
    assert active is not made and _env(home) == f"CTX_KEY_111_MEMBERS={active.secret}\n"
    assert cli._stopped_runs(str(home)) == {}


def test_a_set_that_reached_an_older_ctx_twice_is_told_by_the_audit_trail(older, tmp_path, capsys):
    """The set it refuses for the new fields once, then the one in the older form twice."""
    home = _home(tmp_path)
    _on_set(older, lambda send: send(), _twice)
    assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    (made,) = _active(older)
    assert "older than 5.103.57" in out and "nothing was created" not in out and made.id in out, out
    assert _provision(home, "members") == 0
    (active,) = _active(older)
    assert not made.active and _env(home) == f"CTX_KEY_111_MEMBERS={active.secret}\n"


def test_a_refusal_whose_key_cannot_be_read_keeps_the_note(ctx, tmp_path, monkeypatch, capsys):
    """After the 409 the list of keys does not answer: whether the key is this run's own stays open, the note
    stays, and the repeat retires the key."""
    home = _home(tmp_path)
    _on_set(ctx, _twice)
    real, sets = cli._manage_once, []

    def unlisted(url, key, payload):
        if payload["action"] == "keyset-provision":
            sets.append(payload)
        elif sets:
            raise cli._client.CtxApiError("connection error: reset by peer")
        return real(url, key, payload)

    with monkeypatch.context() as broken:
        broken.setattr(cli, "_manage_once", unlisted)
        capsys.readouterr()
        assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    assert "nothing was created" not in out and "could not be read" in out and "Run the same command again" in out, out
    (made,) = _active(ctx)
    assert _provision(home, "members") == 0
    (active,) = _active(ctx)
    assert not made.active and _env(home) == f"CTX_KEY_111_MEMBERS={active.secret}\n"


def test_a_refusal_for_another_run_s_key_leaves_no_note(ctx, tmp_path, monkeypatch):
    """The key in the way carries another reference: nothing of this run is there, and no audit row is asked for."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    gate = race._Gate(monkeypatch, "before")
    result = gate.start(lambda: _provision(host_a, "members"))
    assert _provision(host_b, "members") == 0
    gate.finish()
    assert result == [1] and cli._stopped_runs(str(host_a)) == {} and not ctx.requests("/api/audit")
    (key,) = _active(ctx)
    assert _env(host_b) == f"CTX_KEY_111_MEMBERS={key.secret}\n"


@pytest.mark.parametrize("why", ["a key made since", "the own key administers"])
def test_a_refusal_names_no_key_of_another_tenant(ctx, tmp_path, monkeypatch, capsys, why):
    """The key provision runs with is a server admin's: ctx lists it the keys of every tenant, and another tenant has
    had a key of this label for long."""
    ctx.keys[ADMIN_KEY].admin = True
    foreign = ctx.add_key(secret="ctx_other_tenant_000001", tenant="u", home="u:d33-members", label=LABEL)
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    (own,) = [key for key in _active(ctx) if key is not foreign]
    gate = race._Gate(monkeypatch, "before")
    result = gate.start(lambda: _provision(home, "members", "--replace"))
    if why == "a key made since":
        cause = _by_hand(ctx).id
    else:
        own.role, cause = "admin", "is not a member key"
    capsys.readouterr()
    gate.finish()
    out = capsys.readouterr().out
    assert result == [1] and cause in out and foreign.id not in out and own.active and foreign.active, out


# -- the reference on the key instead of the audit trail ------------------------------------------------


def test_a_lost_answer_is_repeated_behind_a_proxy_that_sets_its_own_request_id(ctx, tmp_path):
    """Such a proxy leaves nothing in the audit trail that ties the key to the run; its client_ref does."""
    home = _home(tmp_path)
    ctx.keeps_request_ids = False

    def lose(send):
        send()
        return 502, {"error": "bad gateway"}, None

    _on_set(ctx, lose)
    assert _provision(home, "members") == 1
    (stopped,) = _active(ctx)
    assert _provision(home, "members") == 0
    (active,) = _active(ctx)
    assert not stopped.active and _env(home) == f"CTX_KEY_111_MEMBERS={active.secret}\n"
    assert not ctx.requests("/api/audit"), "the key says who made it"


# -- an older ctx -----------------------------------------------------------------------------------------


def test_an_older_ctx_gets_the_set_as_0_21_1_sent_it_and_the_run_says_so(older, tmp_path, capsys):
    home = _home(tmp_path)
    assert _provision(home, "members") == 0
    out = capsys.readouterr().out
    assert "older than 5.103.57" in out and "audit trail" in out and "every active key" not in out, out
    (first,) = _active(older)
    assert _provision(home, "members", "--replace") == 0
    out = capsys.readouterr().out
    assert "older than 5.103.57" in out and "every active key of the label" in out, out
    (second,) = _active(older)
    assert not first.active and _env(home) == f"CTX_KEY_111_MEMBERS={second.secret}\n"
    refused, plain, refused_too, rotated = _specs(older)
    assert set(refused) - set(plain) == {"replace_ids", "client_ref"} == set(refused_too) - set(rotated)
    assert [plain["replace_label"], rotated["replace_label"]] == [False, True]
    assert (first.request_id, second.request_id) == (refused["client_ref"], refused_too["client_ref"])
    assert len(_labelled(older)) == 2 and cli._stopped_runs(str(home)) == {}


@pytest.mark.parametrize(
    ("status", "payload"),
    [
        (400, {"success": False, "error": "keys[0]: replace_ids[0] is not a key id"}),
        (400, {"success": False, "error": 'Invalid data format: json: unknown field "scope_narrowing"'}),
        (403, {"success": False, "error": 'unknown field "client_ref"'}),
        (400, {"error": 'unknown field "client_ref"'}),  # not ctx's form: something before it
    ],
)
def test_another_refusal_is_not_taken_for_an_older_ctx(ctx, tmp_path, capsys, status, payload):
    home = _home(tmp_path)
    _on_set(ctx, lambda send: (status, payload, None))
    assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    assert "older than" not in out and len(_specs(ctx)) == 1 and not _labelled(ctx), out


def test_the_fake_takes_replace_ids_and_client_ref_as_ctx_does(ctx):
    """keyset-provision of ctx 5.103.57 (go:internal/handler/keyset_provision.go checkKeysetShape,
    go:internal/store/keyset.go keysetLabelsTakenTx, keysetReplaceIDsTx, keysetReplaceTx)."""
    own = ctx.add_key(secret="ctx_member_lab_a_000001", tenant="t", home="t:main", label="lab-a")
    gone = ctx.add_key(secret="ctx_member_lab_a_000002", tenant="t", home="t:main", label="lab-a", active=False)
    other = ctx.add_key(secret="ctx_member_lab_b_000001", tenant="t", home="t:main", label="lab-b")
    foreign = ctx.add_key(secret="ctx_foreign_lab_a_00001", tenant="u", home="u:main", label="lab-a")
    admin = ctx.add_key(secret="ctx_admin_lab_c_0000001", tenant="t", home="t:main", label="lab-c", role="admin")

    def provision(**spec):
        spec = {"label": "lab-a", "home_scope": "s1", **spec}
        body = {"action": "keyset-provision", "data": {"scopes": ["s1"], "keys": [spec]}}
        return ctx._answer("POST", "/api/manage", "keyset-provision", body, ADMIN_KEY, [], [])[:2]

    assert provision(replace_ids=[own.id], replace_label=True)[0] == 400
    assert provision(replace_ids=["urn:uuid:" + own.id])[0] == 400
    assert provision(client_ref="x" * 65)[0] == 400
    for ids in ([], [gone.id], [other.id], [foreign.id]):
        assert provision(replace_ids=ids)[0] == 409, "an active key of the label is not named"
    status, answer = provision(replace_ids=[own.id, other.id])
    assert (status, answer["labels"]) == (409, ["lab-a"]) and other.id in answer["error"]
    status, answer = provision(label="lab-c", replace_ids=[admin.id])
    assert status == 409 and "not a member key" in answer["error"]
    assert own.active and other.active and foreign.active and admin.active and "t:s1" not in ctx.scopes
    status, answer = provision(replace_ids=[gone.id, own.id.upper()], client_ref="mine")
    assert status == 200 and answer["keys"][0]["client_ref"] == "mine" and not own.active
    listed = {key["id"]: key for key in ctx._api_key_list(ctx.keys[ADMIN_KEY], {})["keys"]}
    assert listed[answer["keys"][0]["id"]]["client_ref"] == "mine" and "client_ref" not in listed[other.id]
