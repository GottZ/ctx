"""``access provision`` in the fourth review round of the plugin layer: a variable that more than one
line of the profile's ``.env`` sets, the size and the readability of the profile's provision records,
and the proof that ties a key whose answer was lost to the run that made it."""

from __future__ import annotations

import json
import urllib.error
import urllib.request
import uuid

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_review_r4c")
cli = ah.plugin_module(_PKG, "memory.access_cli")

ADMIN_KEY = "ctx_admin_MARKED_FAKE_KEY_r4c"
LABEL = "hermes:discord:111:members"
VAR = "CTX_KEY_111_MEMBERS"


@pytest.fixture(params=[False, True], ids=["ctx", "older ctx"])
def ctx(fake_ctx, monkeypatch, tmp_path, request):
    fake_ctx.without_replace_ids = request.param  # before 5.103.57: the run then sends what 0.21.1 sent
    fake_ctx.add_key(secret=ADMIN_KEY, tenant="t", home="t:main", role="admin")
    ah.install(monkeypatch, v8=True, secrets={"CTX_BASE_URL": fake_ctx.url, "CTX_ADMIN": ADMIN_KEY})
    monkeypatch.setenv("CTX_ADMIN", ADMIN_KEY)
    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "process-home"))
    return fake_ctx


def _home(root, profile="members"):
    home = root / "profiles" / profile
    home.mkdir(parents=True, exist_ok=True)
    return home


def _provision(home, group="members", *extra, server="discord:111"):
    argv = ["provision", "--server", server, "--profile", "members", "--group", group]
    return cli.run_access([*argv, "--admin-key-env", "CTX_ADMIN", *extra], hermes_home=str(home))


def _labelled(fake, label=LABEL):
    return [key for key in fake.keys.values() if key.label == label]


def _active(fake, label=LABEL):
    return [key for key in _labelled(fake, label) if key.active]


def _sent(fake, action):
    """What ctx decoded; an older ctx refuses the set that names ``replace_ids`` first (400), nothing done."""
    return [r.body for r in fake.requests("/api/manage") if r.action == action and r.status != 400]


def _note(home):
    """The one note of a run of *home* that sent its set and wrote no ``.env`` line."""
    (note,) = cli._stopped_runs(str(home)).values()
    assert note["label"] == LABEL
    return note


def _env(home):
    return (home / ".env").read_text(encoding="utf-8")


# -- finding 4816707261: a variable that more than one line sets -----------------------------------
# Hermes' writer replaces the first line that sets the variable, and a later line wins when the profile
# reads the file; the earlier writer of provision dropped the later lines. A run that made a key and then
# found the variable shadowed advised the same command again, and every repeat retired its key, made
# another one and found the same later line.


@pytest.mark.parametrize(
    "lines",
    [
        f"{VAR}=\nKEEP=1\n{VAR}=\n",  # two empty assignments
        f"{VAR}=ctx_hand_set_value_1234567890\nKEEP=1\nexport {VAR} = \n",  # a value, then an empty one
    ],
    ids=["two-empty", "value-then-empty"],
)
def test_a_variable_more_than_one_line_sets_sends_nothing_until_the_lines_are_one(ctx, tmp_path, capsys, lines):
    home = _home(tmp_path)
    (home / ".env").write_text(lines, encoding="utf-8")
    for _attempt in range(2):  # the repeat the run's message would advise
        rc = _provision(home)
        out = capsys.readouterr().out
        assert rc == 1 and VAR in out and "2 lines" in out and "nothing was sent" in out, out
    assert ctx.count() == 0 and not _labelled(ctx), "no request and no key while the variable is set twice"
    assert _env(home) == lines, "the operator's lines stay as they are"
    (home / ".env").write_text(f"KEEP=1\n{VAR}=\n", encoding="utf-8")  # the operator keeps one line
    assert _provision(home) == 0
    (key,) = _active(ctx)
    assert len(_labelled(ctx)) == 1 and cli._env_values(str(home)) == {"KEEP": "1", VAR: key.secret}


# -- finding 4816373535 (the reply 4816715862): a lost answer proves no key by its time --------------
# A run whose set got no clear answer is repeated; without the key's id (the answer never came) the
# repeat matched a key of the label by ctx's created_at within minutes of the note. Another machine with a
# profile of this name makes such a key when the first run's set never reached ctx, and the repeat retired
# it. The run now chooses the set's X-Request-ID before it sends and notes it; ctx records the request id
# in the audit row of every key the set makes, and only the key whose create row carries the noted id is
# the stopped run's.


def _unsent(monkeypatch):
    """The set never reaches ctx and no answer comes (a proxy's 502 before ctx, a timeout): nothing made."""
    real = cli._manage_once

    def unsent(url, key, payload):
        if payload.get("action") == "keyset-provision":
            raise cli._client.CtxApiError("connection error: timed out")
        return real(url, key, payload)

    monkeypatch.setattr(cli, "_manage_once", unsent)
    return real


def _lost(monkeypatch):
    """ctx commits the set; its answer is lost on the way back (no key id reaches the run)."""
    real = cli._manage_once

    def lost(url, key, payload):
        answer = real(url, key, payload)
        if payload.get("action") == "keyset-provision":
            raise cli._client.CtxApiError("connection error: reset by peer")
        return answer

    monkeypatch.setattr(cli, "_manage_once", lost)
    return real


@pytest.mark.parametrize("replace", [(), ("--replace",)], ids=["repeat", "replace"])
@pytest.mark.parametrize("other_group", ["a-b", "a_b"])
def test_a_set_that_never_reached_ctx_retires_no_key_another_machine_made_since(
    ctx, tmp_path, monkeypatch, capsys, replace, other_group
):
    """Machine A's set for ``a_b`` never reached ctx; machine B (a profile of the same name, no shared
    lock) provisions ``a-b`` or ``a_b`` of the same server right after: same label, same scope, a key made
    within the note's minutes. A's repeat, with or without ``--replace``, must not take it for its own."""
    host_a, host_b = _home(tmp_path / "host-a"), _home(tmp_path / "host-b")
    real = _unsent(monkeypatch)
    assert _provision(host_a, "a_b") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    assert not _labelled(ctx) and _note(host_a).get("group") == "a_b"
    assert _provision(host_b, other_group) == 0
    (b_key,) = _active(ctx)
    capsys.readouterr()
    assert _provision(host_a, "a_b", *replace) == 1
    out = capsys.readouterr().out
    assert b_key.id in out and "no run of this profile left it" in out and "Nothing was created" in out, out
    assert b_key.active and not _sent(ctx, "api-key-update") and len(_sent(ctx, "keyset-provision")) == 1
    assert _env(host_b) == f"{VAR}={b_key.secret}\n" and not (host_a / ".env").exists()


@pytest.mark.parametrize("replace", [(), ("--replace",)], ids=["repeat", "replace"])
def test_a_lost_answer_is_tied_to_its_key_by_the_request_id_ctx_recorded(ctx, tmp_path, monkeypatch, replace):
    """Guard and form: the run notes the request id it sends the set with, ctx keeps it in the key's create
    row, and the repeat (with or without ``--replace``) retires exactly that key."""
    home = _home(tmp_path)
    real = _lost(monkeypatch)
    assert _provision(home, "members") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    (stopped,) = _active(ctx)
    note = _note(home)
    assert "id" not in note and len(note.get("request", "")) == 32, note
    assert stopped.request_id == note["request"], "the set carried the noted X-Request-ID"
    noted = [
        (row["action"], row["entity_key"]) for row in ctx.audit if row["metadata"]["request_id"] == note["request"]
    ]
    assert noted == [("create", stopped.id)]
    assert _provision(home, "members", *replace) == 0
    (active,) = _active(ctx)
    assert not stopped.active and active is not stopped and _env(home) == f"{VAR}={active.secret}\n"
    assert cli._stopped_runs(str(home)) == {}


def test_a_request_id_a_proxy_replaced_proves_no_key(ctx, tmp_path, monkeypatch, capsys):
    """A proxy in front of an older ctx sets its own X-Request-ID: the key's create row carries another id, so
    the lost answer's key is not tied to the run; the repeat names it with the way by hand, deactivates
    nothing and makes nothing. (From 5.103.57 on the key carries the run's reference: test_provision_replace_ids.)"""
    ctx.keeps_request_ids, ctx.without_replace_ids = False, True
    home = _home(tmp_path)
    real = _lost(monkeypatch)
    assert _provision(home, "members") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    (stopped,) = _active(ctx)
    capsys.readouterr()
    assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    assert stopped.id in out and "api-key-update" in out and "Nothing was created" in out, out
    assert stopped.active and not _sent(ctx, "api-key-update") and len(_sent(ctx, "keyset-provision")) == 1


def test_an_audit_trail_ctx_does_not_answer_retires_nothing(ctx, tmp_path, monkeypatch, capsys):
    """The repeat cannot read the key's audit row (an older ctx, which answers 503): it neither retires nor
    rotates, and sends no set; once the trail answers, the repeat goes on."""
    ctx.without_replace_ids = True
    home = _home(tmp_path)
    real = _lost(monkeypatch)
    assert _provision(home, "members") == 1
    monkeypatch.setattr(cli, "_manage_once", real)
    (stopped,) = _active(ctx)
    real_audit = ctx._audit
    monkeypatch.setattr(ctx, "_audit", lambda caller, query: (503, {"success": False, "error": "busy"}))
    capsys.readouterr()
    assert _provision(home, "members") == 1
    out = capsys.readouterr().out
    assert "audit" in out and "HTTP 503" in out and "nothing was created" in out, out
    assert stopped.active and not _sent(ctx, "api-key-update") and len(_sent(ctx, "keyset-provision")) == 1
    monkeypatch.setattr(ctx, "_audit", real_audit)
    assert _provision(home, "members") == 0 and not stopped.active


def test_the_fake_keeps_a_valid_request_id_and_serves_a_tenant_its_key_rows(ctx):
    """``X-Request-ID`` (go:middleware.go:186-212): a valid id is kept, any other replaced; the key's
    create row carries it (migration 160); ``GET /api/audit`` serves a tenant-admin its own tenant's rows
    and a member key nothing (go:middleware.go RequireAdminOrTenantAdmin)."""
    member = ctx.add_key(secret="ctx_member_key_r4c_fake_1", tenant="t", home="t:d2ix-members", label=LABEL)
    foreign = ctx.add_key(secret="ctx_foreign_key_r4c_fake_1", tenant="u", home="u:main", label=LABEL)

    def call(path, secret, request_id="", body=None):
        headers = {"X-Context-Key": secret, "Content-Type": "application/json"}
        headers.update({"X-Request-ID": request_id} if request_id else {})
        data = json.dumps(body).encode("utf-8") if body is not None else None
        request = urllib.request.Request(f"{ctx.url}{path}", data=data, headers=headers)  # noqa: S310
        try:
            with urllib.request.urlopen(request, timeout=5) as answer:  # noqa: S310 — the fake on 127.0.0.1
                return answer.status, json.loads(answer.read()), answer.headers.get("X-Request-ID")
        except urllib.error.HTTPError as answer:
            return answer.code, json.loads(answer.read()), answer.headers.get("X-Request-ID")

    made = {"scopes": ["d2ix-k"], "keys": [{"label": "x", "home_scope": "d2ix-k", "allowed_scopes": []}]}
    status, answer, echoed = call("/api/manage", ADMIN_KEY, "0a1b-2c3d", {"action": "keyset-provision", "data": made})
    assert status == 200 and echoed == "0a1b-2c3d", answer
    key_id = answer["keys"][0]["id"]
    status, trail, _id = call(f"/api/audit?entity=api_key&id={key_id}", ADMIN_KEY)
    assert status == 200 and [(r["action"], r["metadata"]["request_id"]) for r in trail["rows"]] == [
        ("create", "0a1b-2c3d")
    ]
    assert call(f"/api/audit?entity=api_key&id={foreign.id}", ADMIN_KEY)[:2] == (
        200,
        {"success": True, "entity": "api_key", "rows": []},
    )
    assert call(f"/api/audit?entity=api_key&id={key_id}", member.secret)[0] == 403
    for sent, kept in (("not-hex", False), ("a" * 65, False), ("ABC-123", True)):
        assert (call("/api/whoami", "no-such-key", sent)[2] == sent) is kept


def test_a_variable_one_line_sets_is_no_duplicate(ctx, tmp_path):
    """Guard: one assignment of the variable (an empty one), a comment that names it and another variable
    whose name begins with it are one line that sets it."""
    home = _home(tmp_path)
    (home / ".env").write_text(f"# {VAR}=old\n{VAR}_OLD=1\n{VAR}=\n", encoding="utf-8")
    assert _provision(home) == 0
    (key,) = _active(ctx)
    assert cli._env_values(str(home)) == {f"{VAR}_OLD": "1", VAR: key.secret}


# -- finding 4816707266: the records of the profile home at the target's size, never overwritten -------
# ctx_state/access-provision.keys holds one record per key the home made (about 250 bytes; 261 fit in
# the 64 KiB the status files are read with, 157 of the longest form). Read through the status reader, a
# larger file read as empty, and the next write replaced it with one record: every other group lost the
# record that ties its key to it. A file that cannot be read was overwritten the same way.

OTHER_CTX = "https://another-ctx.example"


def _records(home):
    return json.loads((home / "ctx_state" / cli.KEYS_FILE).read_text(encoding="utf-8"))


def _seed(home, count, *, url=OTHER_CTX):
    """*count* records of the longest form for keys of another ctx server, written as the home writes
    them (the status writer: one JSON object, keys sorted)."""
    records = {
        str(uuid.UUID(int=index + 1)): {
            "label": f"hermes:{'x' * 32}:{10**19 + index}:{'p' * 64}",
            "platform": "x" * 32,
            "server": str(10**19 + index),
            "group": "g" * 32,
            "variable": f"CTX_KEY_{10**19 + index}_{'P' * 34}"[:64],
            "digest": "0123456789abcdef",
            "url": url,
            "tenant": "t",
        }
        for index in range(count)
    }
    path = home / "ctx_state" / cli.KEYS_FILE
    path.parent.mkdir(parents=True, exist_ok=True)
    cli._status._write_json_file(
        path, {**json.loads(path.read_text(encoding="utf-8")), **records} if path.exists() else records
    )
    return set(records)


def test_records_of_the_target_size_are_kept_and_still_rotate(ctx, tmp_path):
    """2 000 groups of other servers recorded in one profile home (the target: 1 000 servers, 2 000
    groups): a run for another server keeps every record, and the first group still rotates with
    --replace, which only its record allows."""
    home = _home(tmp_path)
    assert _provision(home, server="discord:1") == 0
    seeded = _seed(home, 2000)
    assert (home / "ctx_state" / cli.KEYS_FILE).stat().st_size > 64 * 1024
    assert _provision(home) == 0
    records = _records(home)
    assert seeded <= set(records) and len(records) == 2002, len(records)
    assert _provision(home, "members", "--replace", server="discord:1") == 0
    assert seeded <= set(_records(home))


@pytest.mark.parametrize("name", [cli.KEYS_FILE, cli.PENDING_FILE])
@pytest.mark.parametrize("damage", ["cut-off", "too-large", "a-directory"])
def test_a_record_file_that_cannot_be_read_is_not_replaced_and_nothing_is_sent(ctx, tmp_path, capsys, name, damage):
    home = _home(tmp_path)
    path = home / "ctx_state" / name
    path.parent.mkdir(parents=True)
    if damage == "a-directory":
        path.mkdir()
    else:
        text = '{"0190-cut-off": {"label": "hermes:disc' if damage == "cut-off" else "{" + " " * (8 << 20) + "}"
        path.write_text(text, encoding="utf-8")
    before = None if path.is_dir() else path.read_bytes()
    capsys.readouterr()
    assert _provision(home) == 1
    out = capsys.readouterr().out
    assert name in out and "cannot be read" in out and "nothing was sent" in out, out
    assert ctx.count() == 0 and (path.is_dir() if before is None else path.read_bytes() == before)


def test_a_write_beyond_the_bound_leaves_the_records_readable(ctx, tmp_path, monkeypatch, capsys):
    """The writer never writes what the reader would refuse: a run whose record would pass the bound
    keeps the records as they were and names the key it could not record."""
    home = _home(tmp_path)
    seeded = _seed(home, 3)
    before = (home / "ctx_state" / cli.KEYS_FILE).read_text(encoding="utf-8")
    monkeypatch.setattr(cli, "PROVISION_STATE_MAX_BYTES", len(before.encode("utf-8")) + 64)
    capsys.readouterr()
    assert _provision(home) == 0
    assert f"{cli.KEYS_FILE} does not record this key" in capsys.readouterr().out
    assert set(_records(home)) == seeded


def test_records_of_keys_ctx_no_longer_has_active_go_once_their_line_is_gone(ctx, tmp_path):
    """Records of deactivated keys do not pile up: a run drops the record of a key of the same ctx and
    tenant that its check did not find active, unless the key is still in its variable's line (a group
    cut off at ctx rotates with --replace later). Records of another ctx stay."""
    home = _home(tmp_path)
    for server in ("1", "2", "3"):
        assert _provision(home, server=f"discord:{server}") == 0
    gone, cut = (_active(ctx, f"hermes:discord:{server}:members")[0] for server in ("2", "3"))
    gone.active = cut.active = False  # deactivated by hand; server 2's line removed as well
    (home / ".env").write_text(
        "".join(line for line in _env(home).splitlines(keepends=True) if not line.startswith("CTX_KEY_2_")),
        encoding="utf-8",
    )
    elsewhere = _seed(home, 1)
    assert _provision(home, server="discord:4") == 0
    records = _records(home)
    assert gone.id not in records and cut.id in records and elsewhere <= set(records), records
    assert len(records) == 4
    assert _provision(home, "members", "--replace", server="discord:3") == 0


def test_the_record_of_an_active_key_whose_line_is_gone_stays(ctx, tmp_path, capsys):
    """Guard of the pruning: a key ctx still has active keeps its record although its line was removed
    (by hand, or a run that stopped before its line), so the group is still told it can rotate it."""
    home = _home(tmp_path)
    assert _provision(home, server="discord:1") == 0
    (first,) = _active(ctx, "hermes:discord:1:members")
    (home / ".env").write_text("", encoding="utf-8")
    assert _provision(home, server="discord:2") == 0
    assert first.id in _records(home)
    capsys.readouterr()
    assert _provision(home, server="discord:1") == 1
    out = capsys.readouterr().out
    assert first.id in out and "of this group" in out and "--replace makes a new key" in out, out
