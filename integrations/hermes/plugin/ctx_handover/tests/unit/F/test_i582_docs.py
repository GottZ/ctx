"""GottZ/ctx#582: the documentation names what the plugin sends and answers beyond the paired machines, and both
triggers of the second model call.

Each test runs the code path first and then reads the sentences about it, on every page that carries them: the front
page and ``docs/security.md`` (network, inbound), ``docs/reference.md`` and the settings form in ``plugin.yaml``
(``inbound``, ``refine``). Red before the change, on 0.1.5: the pages said the plugin talks only to the paired machines,
that the routes exist once a device is paired (``on`` = always), and that the main model is asked when the side
question's answer "is missing or does not parse"."""

from __future__ import annotations

import http.server
import json
import threading
import time

import pytest

from ctx_handover.engine import ctxrecords, pairing, refine
from ctx_handover.engine.model import Options
from ctx_handover.engine.server import Request
from ctx_handover.tests.conftest import PLUGIN_ROOT
from ctx_handover.tests.fakes.planning_fake import ScriptedModel, env_facts, fake_redact
from ctx_handover.tests.fakes.surfaces_fake import FakeBackend, FakeCtxServer, FakeOutboxLedger
from ctx_handover.tests.unit.C.test_server import ALL, Listener, body_of, unsigned_hello

from ._docs import doc, flat
from .test_commands import _plugin, _slash
from .test_ctxrecords import ROOT_A, _data
from .test_i_readme import TOKEN_ONLY, _Providers

TRIGGERS = "its answer is missing, fails, times out or does not parse as a valid reply"


def _point(page: str, lead: str, end: str) -> str:
    """The text of ``page`` from ``lead`` up to ``end``, whitespace as single spaces."""
    return flat(doc(page)).split(lead, 1)[1].split(end, 1)[0]


def _setting(key: str) -> str:
    """The description of one setting in the form of ``plugin.yaml``."""
    return _manifest().split(f" {key}: type:", 1)[1].split(" description: ", 1)[1].split(" label: ", 1)[0]


def _manifest() -> str:
    return flat((PLUGIN_ROOT / "plugin.yaml").read_text(encoding="utf-8"))


def _network() -> dict[str, str]:
    return {
        "README.md": _point("README.md", "- **Network:**", "- **Sent to the other machine:**"),
        "security, plain words": _point("docs/security.md", "- **Network.**", "- **Your AI model"),
        "security, disclosure": _point("docs/security.md", "**Network:**", "**Inbound:**"),
    }


@pytest.mark.parametrize(
    "where", ["listen_url", "webapp.public_url", "dashboard.public_url"], ids=["listen", "webapp", "dashboard"]
)
def test_setup_asks_this_machines_own_address_and_the_docs_say_so(fake_host, monkeypatch, where):
    """``/handover setup`` sends one GET without credentials to the address of this machine: ``listen_url``, else
    ``webapp.public_url``, else ``dashboard.public_url`` — plain HTTP when the address says so, nothing when none is
    set."""
    for name in ("http_proxy", "https_proxy", "all_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.setenv("no_proxy", "127.0.0.1")

    seen: list[dict[str, str]] = []

    class Handler(_Providers):
        def do_GET(self) -> None:  # http.server API name
            seen.append({k.lower(): v for k, v in self.headers.items()})
            super().do_GET()

    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    server.hits = []  # type: ignore[attr-defined]
    server.answer = TOKEN_ONLY  # type: ignore[attr-defined]
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        url = f"http://127.0.0.1:{server.server_address[1]}"
        unused = "http://127.0.0.1:9"  # a lower-ranked address: never asked
        config = {"dashboard": {"public_url": unused}}
        if where == "listen_url":
            config["webapp"] = {"public_url": unused}
            config["plugins"] = {"entries": {"ctx_handover": {"settings": {"listen_url": url}}}}
        else:
            config[where.split(".")[0]] = {"public_url": url}
        backend = FakeBackend(peers=[])
        backend.config_data = config
        out = _slash(_plugin(backend)[0], "setup")
        assert server.hits == ["/api/auth/providers"], (server.hits, out)  # type: ignore[attr-defined]
        bare = FakeBackend(peers=[])
        bare.config_data = {}
        assert "Address: not set yet" in _slash(_plugin(bare)[0], "setup")
        assert len(server.hits) == 1  # type: ignore[attr-defined]
    finally:
        server.shutdown()
        server.server_close()
        thread.join(5)
    assert not {"authorization", "cookie", "x-hermes-session-token"} & set(seen[0]), seen

    for page, text in _network().items():
        assert "only to the machines you pair" not in text, page
    front, short, full = _network().values()
    asks = "asks this machine's own address"
    assert (
        f"`/handover setup` also {asks} (`listen_url`, else the `public_url` of `webapp` or `dashboard`) once" in front
    )
    assert f"`/handover setup` {asks} once" in short
    for clause in (
        "a GET without the dashboard's credential at `listen_url`, else at `webapp.public_url` or "
        "`dashboard.public_url`",
        "over plain HTTP when that address starts with `http://`",
        "no request while none of the three is set",
    ):
        assert clause in full, clause


def test_the_request_of_setup_follows_a_redirect_and_the_docs_say_so(fake_host, monkeypatch):
    """The one GET of ``/handover setup`` goes where the address redirects it (a sign-in page in front of the
    dashboard, for example)."""
    for name in ("http_proxy", "https_proxy", "all_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.setenv("no_proxy", "127.0.0.1")

    class Redirect(_Providers):
        def do_GET(self) -> None:  # http.server API name
            if self.path != "/sign-in":
                self.server.hits.append(self.path)  # type: ignore[attr-defined]
                self.send_response(302)
                self.send_header("Location", "/sign-in")
                self.send_header("Content-Length", "0")
                self.end_headers()
            else:
                super().do_GET()

    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Redirect)
    server.hits = []  # type: ignore[attr-defined]
    server.answer = TOKEN_ONLY  # type: ignore[attr-defined]
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        backend = FakeBackend(peers=[])
        backend.config_data = {"webapp": {"public_url": f"http://127.0.0.1:{server.server_address[1]}"}}
        _slash(_plugin(backend)[0], "setup")
    finally:
        server.shutdown()
        server.server_close()
        thread.join(5)
    assert server.hits == ["/api/auth/providers", "/sign-in"], server.hits  # type: ignore[attr-defined]
    assert "it follows redirects and uses the proxy settings of the environment" in _network()["security, disclosure"]


def test_each_side_records_in_ctx_after_a_search_and_the_docs_say_so(tmp_path):
    """One finished side is one ``store`` on the ctx server, after one ``search`` for the checkpoint head there; the
    network points name it. The record is made without the consent and waits in the ledger until the operator gives it
    (``allowed``); ``ctx_persist: off`` makes none. A released source, ``export --keep`` included, leaves none
    (``A/test_local_source.py`` ``test_local_source_release_undoes_lock``)."""
    ledger = FakeOutboxLedger(tmp_path / "l.sqlite3")
    ctxrecords.enqueue(ledger, "departure", _data(), redact=lambda s: s)
    order: list[str] = []
    ctx = FakeCtxServer(heads={f"Compaction checkpoint head {ROOT_A}": "0199aaaa-bbbb-7ccc-8ddd-eeeeffff0000"})

    def call_mcp(server, tool, arguments, timeout):
        order.append(tool)
        return ctx.call_mcp(server, tool, arguments, timeout)

    assert ctxrecords.flush(ledger, call_mcp, "ctx", "handover", now=5.0) == 1
    assert order == ["search", "store"]
    provider = {"memory": {"provider": "ctx_checkpoint"}}
    consent = {**provider, "plugins": {"entries": {"ctx_handover": {"mcp_allowlist": ["ctx"]}}}}
    assert ctxrecords.server_for(provider, {}) == "ctx" and not ctxrecords.allowed(provider, "ctx")
    assert ctxrecords.server_for(consent, {}) == "ctx" and ctxrecords.allowed(consent, "ctx")
    assert ctxrecords.server_for(consent, {"ctx_persist": "off"}) is None

    front, short, full = _network().values()
    given = "as memory provider and your consent in `/handover setup`,"
    sends = "this machine sends one redacted record for its side of a handover to your ctx server, after a search there"
    assert f"{given} {sends}" in front and f"{given} {sends}" in short
    assert f"{given} one redacted record for this side of a handover goes to that ctx server" in full
    assert (
        "after a `search` there for the checkpoint head (none for a session that `export --keep` leaves active" in full
    )
    section = _point("docs/security.md", "**ctx (optional):**", "**Core modules used:**")
    for sentence in (
        "A session that `export --keep` leaves active gets no record on this side.",
        "Before your consent nothing is sent: the record of a finished side waits in the plugin's ledger and goes out "
        "once you consent; with `ctx_persist: off` none is made.",
    ):
        assert sentence in section, sentence


def test_inbound_on_answers_an_unsigned_hello_with_a_key_alone_and_the_docs_say_so(tmp_path):
    """``inbound: on`` with a key and no paired device answers ``hello`` without a signature; without a key, or with
    ``auto``, nothing answers. ``pair/redeem`` stays refused without a pairing line made here."""
    on = Listener(tmp_path / "on", settings={"inbound": "on"})
    assert not on.ledger.peers() and not on.ledger.pairing_pending(time.time())
    resp = on.handle(unsigned_hello())
    hello = body_of(resp)
    assert resp.status == 200
    assert set(hello) == {"protocol", "majors", "minor", "instance_id", "listener_pubkey", "pairing_open"}
    assert hello["instance_id"] == on.identity.instance_id and hello["listener_pubkey"] == on.identity.public_b64()
    assert hello["pairing_open"] is False
    dialer = Listener(tmp_path / "dialer").identity
    body = pairing.redeem_body(
        dialer,
        {"code": "CTXH-ABCDEF-0123456789ABCDEF"},
        listener_instance_id=on.identity.instance_id,
        self_name="laptop",
        plugin_version="0.1.10",
    )
    redeem = Request("POST", "pair/redeem", {"content-type": "application/json"}, json.dumps(body).encode(), None)
    refused = on.handle(redeem)  # a well-formed body with a code nobody made here
    assert refused.status == 401 and body_of(refused)["error"]["code"] == "pair_invalid", refused.body
    listing = Request("POST", "sessions/list", {"content-type": "application/json"}, b"{}", None)
    assert on.handle(listing).status == 401

    keyless = Listener(tmp_path / "nokey", identity=False, settings={"inbound": "on"})
    assert keyless.handle(unsigned_hello()).status == 404
    auto = Listener(tmp_path / "auto")
    assert auto.handle(unsigned_hello()).status == 404
    pairing.create_code(auto.ledger, rights=ALL, name_hint="", ttl_s=600)
    assert auto.handle(unsigned_hello()).status == 200

    front = _point("README.md", "- **Inbound:**", "- **Stored credentials:**")
    full = _point("docs/security.md", "**Inbound:**", "**Reads:**")
    row = flat(doc("docs/reference.md")).split("| `inbound` | `auto` | ", 1)[1].split(" |", 1)[0]
    form = _setting("inbound")
    key = "as soon as this profile has a handover key"
    for page, text, clauses in (
        (
            "README.md",
            front,
            (
                "while a device that connects to this machine is paired or a pairing line made here is still valid",
                f"With `inbound: on` they answer {key}, even when no device is paired",
                "pairing, an export (since 0.1.5) or `/handover identity rotate` creates that key",
                "a `hello` request without a signature gets this machine's instance id and public key",
            ),
        ),
        (
            "docs/security.md",
            full,
            (
                "With `inbound: auto` (the default) they answer while a peer that connects here is paired or a pairing "
                "code is pending",
                f"with `inbound: on` {key}, even when no peer is paired",
                "two requests need no signature: `GET hello` returns the protocol version, this gateway's instance id "
                "and public key, and whether a pairing code is pending",
                "`POST pair/redeem` takes only a pending one-time code made here",
            ),
        ),
        (
            "docs/reference.md",
            row,
            ("only while a device that connects to this machine is paired", f"`on` = the routes answer {key}"),
        ),
        (
            "plugin.yaml",
            form,
            ("only while a device that connects to this machine is paired", f"on = {key}"),
        ),
    ):
        for clause in clauses:
            assert clause in text, (page, clause)


def _late(_prompt: str) -> str:
    time.sleep(3)
    return "{}"


def _fails(_prompt: str) -> str:
    raise RuntimeError("provider down")


@pytest.mark.parametrize(
    "side_question",
    [None, lambda _p: None, _fails, _late, lambda _p: "no JSON here"],
    ids=["none", "missing", "fails", "times-out", "does-not-parse"],
)
def test_the_main_model_is_asked_after_each_of_these_side_questions_and_the_docs_name_them(side_question):
    """``refine: auto``: no side question, a missing answer, a failure, a timeout and an unusable reply all lead to
    the call of the main model."""
    model = ScriptedModel(replies=[{"add": []}])
    _ref, report = refine.refine(
        [],
        env_facts("laptop"),
        approx_tokens=1000,
        options=Options(refine_timeout_s=1),
        side_question=side_question,
        llm=model.llm,
        stored=None,
        rows=[{"role": "user", "content": "go on"}],
        redact=fake_redact,
    )
    assert report.used == "llm" and [s[0] for s in model.seen] == ["llm"], report

    for page, text in (
        ("README.md", _point("README.md", "- **Your AI model", "### Disclosure")),
        ("security, plain words", _point("docs/security.md", "- **Your AI model", "## What the lock")),
        ("security, disclosure", _point("docs/security.md", "**Model use", "**ctx (optional):**")),
        ("docs/reference.md", flat(doc("docs/reference.md")).split("| `refine` |", 1)[1].split(" | `", 1)[0]),
        ("plugin.yaml", _setting("refine")),
    ):
        assert TRIGGERS in text, page
