"""The recall of a long turn: its beginning and its end are searched, not the whole message.

ctx refuses a query over 10 KB with HTTP 400 (``go/internal/handler/query.go``), and below that its embedding, its
full-text ranking and its model calls take longer with the text, while Hermes waits 8 s for ``prefetch()``.
"""

from __future__ import annotations

import json
import random
import re
from pathlib import Path

import pytest

from ctx_plugin import checkpoint as _cp
from ctx_plugin import config as cfg
from ctx_plugin.client import CtxApiError
from ctx_plugin.config import INSIGHT_TYPE, SESSION_DIGEST_TYPE
from ctx_plugin.mcp_client import McpClient

CTX_MAX_QUERY_BYTES = 10 * 1024
# ctx knows a password by the name in front of it (``reAssign`` in ``go/internal/sensitivity/sensitivity.go``) and
# raises a question that holds one to the level ``credentials``. White space is ASCII there.
CTX_NAMED_VALUE = re.compile(
    r"""(?i)(?:password|passwd|secret|api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|private[_-]?key)"""
    r"""["']?\s*[:=]\s*["']?([^\s"',;]+)""",
    re.ASCII,
)
LONG = "BEGIN Please check the reverse proxy. " + "A log line that says nothing. " * 700 + "Why is port 8443 mute? END"
JWT = "eyJhbGciOiJIUzI1NiJ9.eyJ" + "zdWIiOiIxMjM0" * 60 + ".dBjftJeZ4CVPmB92K27uhbUJU1p1r_wW1gFWFOEjXk"
KNOWLEDGE = {"id": "k1", "title": "Reverse proxy", "category": "infrastructure", "content": "Port 8443 is the proxy's."}


def _clipped(text: str) -> bool:
    return len(text) <= cfg.DEFAULT_PREFETCH_QUERY_CHARS and text.startswith("BEGIN") and text.endswith("END")


def _ends(out: str) -> list[str]:
    """The beginning and the end an excerpt keeps; each of them can be empty."""
    return [part.strip() for part in f"\n{out}\n".split(cfg._QUERY_GAP)] if out else ["", ""]


def _through_both_cuts(secret: str, limit: int):
    """Long texts with ``secret`` in a line of its own, at every offset around the two cuts of ``clip_query``."""
    words, size = "one more line of a log\n" * 200, limit + 500
    head = (limit - len(cfg._QUERY_GAP)) * 5 // 7
    for cut in (head, size - (limit - len(cfg._QUERY_GAP) - head)):
        for at in range(max(0, cut - len(secret) - 9), cut + 9):
            text = f"{words[:at]}\n{secret}\n"
            yield text + words[: max(size - len(text) - 3, 0)] + "END"


def _setting(tmp_path, value):
    (tmp_path / "ctx.json").write_text(json.dumps({"prefetch_query_chars": value}))
    return cfg.load_ctx_config(str(tmp_path))["prefetch_query_chars"]


# -- the recall ------------------------------------------------------------------


def test_a_turn_ctx_would_refuse_as_a_whole_is_recalled(make_provider):
    p, c = make_provider()
    c.query_result = {"success": True, "sources": [KNOWLEDGE]}
    answer = c.query

    def query(text, **kwargs):  # handler/query.go: len(req.Query) > 10*1024
        if len(text.encode("utf-8")) > CTX_MAX_QUERY_BYTES:
            c.reads.append(("query", text, kwargs))
            raise CtxApiError("Query exceeds 10KB limit", status=400)
        return answer(text, **kwargs)

    c.query = query
    assert len(LONG.encode("utf-8")) > CTX_MAX_QUERY_BYTES
    assert "Reverse proxy" in p.prefetch(LONG)
    assert [(kind, _clipped(text)) for kind, text, _ in c.reads] == [("query", True)]


def test_a_short_turn_is_sent_as_it_is(make_provider):
    p, c = make_provider()
    p.prefetch("What is the state of the backup?")
    assert [text for _, text, _ in c.reads] == ["What is the state of the backup?"]


def test_the_query_for_session_digests_takes_the_same_text(make_provider):
    p, c = make_provider()
    c.query_result = {"success": True, "sources": [KNOWLEDGE]}
    entry = _cp.entry_state(p._entry_key())
    assert entry.type_to_send(SESSION_DIGEST_TYPE) == _cp.TYPE_ASK
    entry.type_answered(SESSION_DIGEST_TYPE, True)
    typed: list[str] = []
    c.query_types = lambda text, types, **_: typed.append(text) or {"success": True, "sources": []}
    p.prefetch(LONG)
    assert typed == [c.reads[0][1]] and _clipped(typed[0])


def test_the_search_that_stands_in_for_a_failed_query_takes_the_same_text(make_provider):
    p, c = make_provider()
    c.query_raises = CtxApiError("connection error: timeout")
    p.prefetch(LONG)
    assert [(kind, _clipped(text)) for kind, text, _ in c.reads] == [("query", True), ("search", True)]


def test_the_search_for_insights_takes_the_same_text(make_provider):
    p, c = make_provider(config={"prefetch_mode": "search"})
    c.search_result = {"success": True, "results": [KNOWLEDGE], "filters": {"types_left_out": [INSIGHT_TYPE]}}
    p.prefetch(LONG)
    assert [(kind, _clipped(text), k.get("types")) for kind, text, k in c.reads] == [
        ("search", True, None),
        ("search", True, [INSIGHT_TYPE]),
    ]


def test_the_recall_over_mcp_takes_the_same_text(make_provider):
    calls: list[tuple[str, dict]] = []

    def dispatch(name, args, **_):
        calls.append((name.rsplit("__", 1)[-1], dict(args)))
        return json.dumps({"result": json.dumps({"confidence": "confident", "sources": [KNOWLEDGE]})})

    p, _ = make_provider()
    text, hits = p._recall(LONG, McpClient(dispatch), within_host_wait=True)
    assert hits == 1 and "Reverse proxy" in text
    assert [(tool, _clipped(args["question"])) for tool, args in calls] == [("query", True)]


def test_a_warmed_up_recall_is_matched_by_the_whole_turn(make_provider):
    p, c = make_provider()
    c.query_result = {"success": True, "sources": [KNOWLEDGE]}
    p.queue_prefetch(LONG)
    p._queue_thread.join(timeout=5.0)
    assert "Reverse proxy" in p.prefetch(LONG)
    assert len(c.reads) == 1 and _clipped(c.reads[0][1]), "the same turn needs no second query"
    other = LONG[:6000] + "MIDDLE" + LONG[6000:]
    limit = cfg.DEFAULT_PREFETCH_QUERY_CHARS
    assert cfg.clip_query(other, limit) == cfg.clip_query(LONG, limit), "premise: only the middle differs"
    p.queue_prefetch(LONG)
    p._queue_thread.join(timeout=5.0)
    p.prefetch(other)
    assert len(c.reads) == 3, "another turn does not get the warmed-up answer"


def test_a_turn_that_is_one_long_secret_is_not_searched_for(make_provider, caplog):
    p, c = make_provider()
    with caplog.at_level("DEBUG", logger="ctx_plugin.provider"):
        assert p.prefetch(JWT * 3) == "" and c.reads == []
    assert ["leave no word of this turn" in r.getMessage() for r in caplog.records].count(True) == 1


def test_the_setting_reaches_the_recall(make_provider):
    p, c = make_provider(config={"prefetch_query_chars": 400})
    p.prefetch(LONG)
    assert len(c.reads[-1][1]) <= 400
    p, c = make_provider(profile="other", config={"prefetch_query_chars": 0})
    p.prefetch(LONG)
    assert c.reads[-1][1] == LONG


def test_the_tools_send_what_the_model_passes(make_provider):
    p, c = make_provider()
    p.handle_tool_call("ctx_query", {"text": LONG})
    p.handle_tool_call("ctx_search", {"query": LONG})
    assert [text for _, text, _ in c.reads] == [LONG, LONG]


# -- clip_query ------------------------------------------------------------------


def test_the_beginning_gets_most_of_the_room():
    out = cfg.clip_query(LONG, 1700)
    assert len(out) <= 1700 and out.startswith("BEGIN") and out.endswith("END")
    head, tail = out.split("\n…\n")
    assert len(head) > 2 * len(tail)


def test_a_text_of_the_limit_is_not_clipped():
    text = "word " * 199 + "words"
    assert len(text) == 1000
    assert cfg.clip_query(text, 1000) == text
    assert "…" in cfg.clip_query(text + "s", 1000)


def test_white_space_around_a_turn_does_not_count():
    text = "a word " * 142 + "ends."
    assert len(text) == 999
    assert cfg.clip_query(f"\n  {text}{' ' * 40}\n", 1000) == text


@pytest.mark.parametrize("space", [" ", "\n"], ids=["spaces", "line breaks"])
def test_words_are_not_cut(space):
    words = [f"word{i:04d}" for i in range(2000)]
    for limit in range(1000, 1010):  # both cuts move through every place in a word
        assert set(cfg.clip_query(space.join(words), limit).replace("…", " ").split()) <= set(words)


def test_no_cut_goes_through_a_word_of_up_to_256_characters():
    """The first and the last word too, which stand at an edge of the text."""
    rng = random.Random(951)  # noqa: S311 - a seeded test sample, not a secret
    whole = {"first": 0, "last": 0}
    for _ in range(3000):
        # at the limit 200 the cuts stand behind 140 characters and 57 in front of the end
        sizes = rng.choices((2, 7, 57, 140, 200, 255, 256, 257, 400), k=rng.randint(1, 30))
        words = ["".join(rng.choices("abcdefghijkmnpqrstuvwxyz23456789/&?%#", k=size)) for size in sizes]
        text, limit = " ".join(words), rng.choice((200, 300, 500, 900, 1000))
        if len(text) <= limit:
            continue
        head, end = _ends(cfg.clip_query(text, limit))
        for part in {*head.split(), *end.split()} - set(words):
            assert any(part in word for word in words if len(word) > 256), part
        room = limit - len(cfg._QUERY_GAP)
        whole["first"] += not head and room * 5 // 7 < len(words[0]) <= 256
        whole["last"] += not end and room - room * 5 // 7 < len(words[-1]) <= 256
    assert min(whole.values()) > 50, "both are met"


@pytest.mark.parametrize(
    "sentence", ["数据库服务器的状态检查", "\u0e23\u0e2b\u0e31\u0e2a\u0e1c\u0e48\u0e32\u0e19"], ids=["chinese", "thai"]
)
def test_a_sentence_without_spaces_at_either_end_is_no_word(sentence):
    text = (sentence * 30)[:220] + "\n" + "a log line\n" * 100 + (sentence * 30)[:225]
    head, end = _ends(cfg.clip_query(text, 300))
    assert text.startswith(head) and text.endswith(end) and len(head) > 200 and len(end) > 80


def test_a_word_longer_than_the_room_is_cut_instead_of_dropped():
    """The only boundaries are far from the two cuts: giving up everything behind them would leave next to nothing."""
    out = cfg.clip_query("first " + "A" * 50_000 + " last", 1000)
    head, tail = out.split("\n…\n")
    assert head.startswith("first A") and tail.endswith("A last") and len(out) == 1000
    out = cfg.clip_query("b" * 257 + " a log line" * 100 + " " + "c" * 257, 200)
    assert _ends(out)[0] == "b" * 140, "a first word of more than 256 characters"


# ctx ends a value at white space and at ``, ; ' "``. A password can hold them, and what stands behind one is as secret.
NAMED = {
    "colon": "password: {}",
    "sign": "DB_PASSWORD={}",
    "spaces": "secret = {}",
    "nested": "env: password: {}",
    "next line": "private_key:\n  {}",
    "far": "password:" + " " * 40 + "{}",
    "sentence": "The password: {} is refused, why?",
    "cjk quotes": "password: 「{}」",
    "low quotes": "password: „{}“",
    "curly quotes": "password: “{}”",
    "backticks": "password: `{}`",
    "not closed": 'password: "{}',
    "json": '{{"user": "x", "api_key": "{}"}}',
    "json in one word": '{{"id":"x.y/x.y/x.y/","api_key":"{}","more":"x.y/x.y/x.y/"}}',
    "url": "https://host.invalid/?client_secret={}&state=x%2Fx%2Fx%2F",
}
VALUES = {
    "random": "Zk7qX2mV9rT4bN8w",
    "words": "correct horse battery staple",
    "two": "Zk7qX2mV9r, T4bN8wQ2sL",
    "signs": "Zk7qX2mV9r'T4bN8w;Q2sL",
    "cjk": "密码数据库Zk7qX2mV9rT4bN8w",
    "hangul": "비밀번호 Zk7qX2mV9rT4bN8w",
    "wide space": "\u3000\u3000\u3000Zk7qX2mV9r T4bN8w",
}
QUOTED = {
    "double": ('password: "{}"', '"'),
    "single": ("'secret': '{}'", "'"),
    "behind another": ('api_key: x secret: "{}"', '"'),
}
INSIDE_QUOTES = {
    "long": "Zk7qX2mV9r " + "kiwi lemon mango " * 9 + "T4bN8wQ2sL",
    "doubled": "Zk7qX2mV9r{0}{0} x\nT4bN8wQ2sL",
    "closed early": "Zk7qX2mV9r x{0} T4bN8wQ2sL",
    "line break": "Zk7qX2mV9r\\{0} x\nT4bN8wQ2sL",
}


@pytest.mark.parametrize("limit", [200, 1000])
@pytest.mark.parametrize(
    ("named", "value"),
    [pytest.param(form, VALUES[v], id=f"{f}-{v}") for f, form in NAMED.items() for v in ("random", "words")]
    + [pytest.param("password: {}", value, id=f"colon-{v}") for v, value in [*VALUES.items()][2:]]
    + [
        pytest.param(form, value.format(sign), id=f"{f} quotes-{v}")
        for f, (form, sign) in QUOTED.items()
        for v, value in INSIDE_QUOTES.items()
    ],
)
def test_a_value_stays_whole_with_its_name_or_not_at_all(named, value, limit):
    secret = named.format(value)
    whole = secret[CTX_NAMED_VALUE.search(secret).start() : secret.index(value) + len(value)]
    pieces = ["DB_", *(value[i : i + 8] for i in range(len(value) - 7))]
    kept = 0
    for text in _through_both_cuts(secret, limit):
        out = cfg.clip_query(text, limit)
        assert len(out) <= limit and out == out.strip() and out.endswith("END"), "the lines behind the value stay"
        kept += whole in out
        assert whole in out or not any(piece in out for piece in pieces), out
    assert kept or limit == 200, "excerpts that keep both are met as well"


def test_no_cut_goes_through_the_line_of_a_name_ctx_knows(monkeypatch):
    """Random texts of names, signs, quotation marks and values, judged by ctx's pattern instead of by examples."""
    monkeypatch.setattr(cfg, "_repeated_values", lambda *_: [])  # the places below are counted from both ends
    names = ["password", "secret", "api_key", "client-secret", "PASSWD", "DB_Password", "user", "x"]
    values = [
        "Zk7qX2mV",
        "9rT4bN8w",
        "correct horse",
        "密码数据",
        "비밀",
        "\u3000",
        "「",
        "„",
        "https://",
        "%20",
        "ü",
        "🧠",
    ]
    signs = [":", "=", ": ", " = ", ":\n  ", *" \n\r\t,;{}[(&?/-_@`"]
    quotes = ['"', "'", '"', "'", '\\"', "\\'", '""', "''", "\\"]
    parts = names + values + signs + quotes
    rng = random.Random(951)  # noqa: S311 - a seeded test sample, not a secret
    crossed = {"head": 0, "end": 0}
    for _ in range(3000):
        limit = rng.choice((200, 1000, 2500))
        room = limit - len(cfg._QUERY_GAP)
        named = [*rng.choices(parts, k=rng.randint(0, 9)), rng.choice(names), rng.choice(signs[:5])]
        mixed = "".join(named + rng.choices(parts, k=rng.randint(1, 20)))
        inside = rng.randint(0, len(mixed))
        if rng.random() < 0.5:
            text = ("a log line\n" * 170)[: max(room * 5 // 7 - inside, 1)] + mixed + "\nand more" * 280 + "."
        else:
            text = "a log line\n" * 240 + mixed + ("\nand more" * 90)[: max(room - room * 5 // 7 - inside, 0)] + "."
        head, end = _ends(cfg.clip_query(text, limit))
        for found in CTX_NAMED_VALUE.finditer(text):
            line = re.compile(r"[^\r\n]*").match(text, found.end(1))
            span = range(found.start() + 1, found.end(1) + len(line[0].rstrip()))
            crossed["head"] += room * 5 // 7 in span
            crossed["end"] += len(text) - (room - room * 5 // 7) in span
            assert len(head) not in span, (found[0], head[-80:])
            assert len(text) - len(end) not in span, (found[0], end[:80])
    assert min(crossed.values()) > 100, "cuts inside such a line are met on both sides"


def _scan_source() -> str:
    root = next((p for p in Path(__file__).resolve().parents if (p / "go" / "go.mod").is_file()), None)
    if root is None:
        pytest.skip("ctx's own rules: only in a checkout of ctx")
    source = (root / "go" / "internal" / "sensitivity" / "sensitivity.go").read_text(encoding="utf-8")
    source = re.sub(r"[`\"] \+(?: //[^\n]*)?\n\t+[`\"]", "", source)  # a pattern written over several lines
    return source.replace("\\\\", "\\").replace('\\"', '"')


def _as_in_go(pattern: re.Pattern[str]) -> str:
    """A pattern with Go's shorthands: Python's mean more characters."""
    for python, go in (
        *((f"[{cfg._SPACE}]", r"\s"), (cfg._SPACE, r"\s"), ("[0-9]{3}", r"\d{3}")),
        *(("(?iu:", "(?i)(?:"), ('\\"', '"')),
    ):
        pattern = pattern.replace(python, go) if isinstance(pattern, str) else pattern.pattern.replace(python, go)
    return pattern


def test_the_names_are_those_ctx_knows():
    """A name ctx learns has to come into the plugin's list as well, or its value can stay without it."""
    names = CTX_NAMED_VALUE.pattern.removeprefix("(?i)(?:").partition(")")[0]
    assert f"(?iu:{names})" in cfg._SECRET_RE.pattern, "u: Go's (?i) takes ſ for s as well"
    assert _as_in_go(cfg._NAMED_VALUE_RE) == _as_in_go(CTX_NAMED_VALUE)
    assert f"`{_as_in_go(CTX_NAMED_VALUE)}`" in _scan_source()


def test_what_raises_a_text_is_what_ctx_has():
    """A rule ctx changes has to change here as well: a text ctx does not raise would keep its bare value."""
    source = _scan_source()
    for pattern in (*map(re.compile, cfg._KNOWN_FORMS), cfg._BASE64_BLOB_RE, cfg._HEX_BLOB_RE):
        assert f"`{_as_in_go(pattern)}`" in source, pattern
    assert _as_in_go(cfg._HASH_LABEL_RE) in source
    assert re.search(rf"hashLabelWindow\s*= {cfg._HASH_LABEL_WINDOW}\n", source)
    assert re.search(rf"base64MinEntropy\s*= {cfg._BASE64_MIN_ENTROPY}\n", source)
    assert re.search(rf"assignMinEntropy\s*= {cfg._VALUE_MIN_ENTROPY}\n", source)
    assert re.search(rf"assignMinLen\s*= {2**cfg._VALUE_MIN_ENTROPY:.0f}\n", source), (
        "n bytes have log2(n) bits at most"
    )
    placeholders = re.search(r"func placeholderValue\(.*?\n}\n", source, re.DOTALL)[0]
    listed, shapes = placeholders.split("return true", 1)
    assert tuple(re.findall(r'"([^"]+)"', listed.split("switch", 1)[1])) == cfg._PLACEHOLDERS
    assert re.findall(r'strings\.(\w+)\((l?v), "([^"]+)"\)', listed.split("switch", 1)[0] + shapes) == [
        *(("Trim", "v", "<>{}[]()"), ("HasPrefix", "v", "$"), ("HasPrefix", "v", "{{"), ("HasPrefix", "v", "<")),
        *(("HasPrefix", "lv", "your"), ("HasSuffix", "lv", "_here")),
        *(("Trim", "lv", "x"), ("Trim", "lv", "*"), ("Trim", "lv", ".")),
    ]
    rules = re.search(r"func Scan\(.*?\n}\n", source, re.DOTALL)[0]
    assert re.findall(r"(re\w+|hexBlobUnlabelled)[.(]", rules) == [
        *("reAWSKey", "rePEMPrivate", "reJWT", "reTokenPrefix", "reAssign", "reBase64Blob", "hexBlobUnlabelled")
    ]


# put together here: as one string a push to GitHub would be blocked
KNOWN_BY_FORM = {
    "aws key": "AKIA" + "Z" * 16,
    "private key": "-----BEGIN RSA PRIVATE" + " KEY-----",
    "github token": "ghp_" + "a1B2" * 9,
    "openai token": "sk-" + "b" * 28,
    "jwt": ".".join(("eyJ" + "a" * 12, "eyJ" + "b" * 14, "c" * 20)),
    "base64": "aB3xK9mP2qR7vT5wZ1nL" + "8jH4gF6dS0cVeY2uI4oP",
    "hex": "0123456789abcdef" * 4,
    "name": "DB_PASSWORD=" + "Qw8eR5tY2uI9oP3a",
    "folded name": "api_\u212aey: " + "Qw8eR5tY2uI9oP3a",
    "vertical tab in the value": "PASSWORD:aaaaaa\v/" + "Qw8eR5tY2u",
}
NOT_KNOWN = {
    "prose": "The secret is stored; the api_key_ref names a secret, never the value.",
    "git sha": "rev " + "a1b2" * 10,
    "low entropy": "password=aaaaaaaa",
    "word": "set password = changeme in the example",
    "word in brackets": "password: [changeme]",
    "template": "api_key: <your-token-value>",
    "variable": "export API_KEY=${CTX_ADMIN_KEY}",
    "braces": "api_key={{vault_admin_key}}",
    "your": "api_key: your-token-goes-in",
    "here": "api_key: (put_the_token_here)",
    "sha256": "SHA256: " + "0123456789abcdef" * 4,
    "digest": "image digest = '" + "0123456789abcdef" * 4,
    "folded label": "\u017fha256: " + "0123456789abcdef" * 4,
    "one letter": "x" * 60,
    "word in many brackets": "secret: ([{redacted}])",
    "x in many brackets": "secret: ([{<x>}])",
    "vertical tab behind the name": "access_token\v:0123456789",
    "lone surrogates": "secret=a\ud800b\udc00c\ud801d",
}


@pytest.mark.parametrize("text", KNOWN_BY_FORM.values(), ids=KNOWN_BY_FORM)
def test_a_text_ctx_raises(text):
    assert cfg._is_raised(f"one {text} two")


@pytest.mark.parametrize("text", NOT_KNOWN.values(), ids=NOT_KNOWN)
def test_a_text_ctx_does_not_raise(text):
    assert not cfg._is_raised(f"one {text} two")


def test_a_dotless_i_makes_no_name_for_ctx():
    """Python's (?i) takes it for an i."""
    assert not cfg._is_raised("ap\u0131_key: " + "Qw8eR5tY2uI9oP3a")


@pytest.mark.parametrize("limit", [200, 1000])
@pytest.mark.parametrize(
    "key",
    ["ghp_" + "a1B2" * 9, "0123456789abcdef" * 4, "Sd4NnNF5Ili43AkLtKby+ZRQnvvns9plDS9BP1NNNLp="],
    ids=["token", "hex", "base64"],
)
@pytest.mark.parametrize(
    "around", ["{}", '["x,y;x,y;' + "x,y;" * 80 + '",{}],["' + "x,y;" * 80 + '"]'], ids=["word", "json"]
)
def test_no_piece_of_a_key_stays(around, key, limit):
    """ctx knows them by their length: 36 characters behind ``ghp_``, 64 of a hex run, 32 of base64."""
    for text in _through_both_cuts(around.format(key), limit):
        out = cfg.clip_query(text, limit)
        assert key in out or not any(key[i : i + 8] in out for i in range(len(key) - 7)), out
    ending = "a log line " * 100 + key
    assert key in cfg.clip_query(ending, limit) or _ends(cfg.clip_query(ending, limit))[1] == ""


PEM = "-----BEGIN PRIVATE KEY-----" + ("\n" + "MIIEvQIBADANBgkq" * 4) * 50 + "\nq83vEjRWeJA="  # RSA with 4096 bits
PEM_HEADERS = "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,0011\n"
QUOTED_LINES = 'password: "' + "correct horse\n" * 200 + 'battery staple"'


@pytest.mark.parametrize(
    ("before", "key", "behind"),
    [
        ("a log line\n", JWT, "\nand more"),
        ("数据库服务器", JWT, "网络连接状态"),
        ("a log line\n", PEM, "\n-----END PRIVATE KEY-----"),
        ("a log line\n", PEM_HEADERS + PEM[27:], "\n-----END RSA PRIVATE KEY-----"),
        ("a log line\n", QUOTED_LINES, "\nand more"),
    ],
    ids=["jwt", "jwt in cjk", "pem", "pem with headers", "quoted lines"],
)
def test_a_secret_longer_than_a_word_is_left_out_whole(before, key, behind):
    """ctx knows a JWT by its three parts and a private key by its first line, not by what a cut would leave of them."""
    room = 1000 - len(cfg._QUERY_GAP)
    head, tail = room * 5 // 7, room - room * 5 // 7
    for inside in [*range(1, 90), *range(90, min(len(key), head), 40)]:
        kept = (before * 200)[: head - inside]
        kept = kept[: kept.rfind("\n") + 1] or kept
        assert _ends(cfg.clip_query(kept + key + behind * 200, 1000))[0] == kept.strip()
    for inside in range(1, tail - 9):
        kept = (behind * 200)[: tail - inside - 1] + "."
        assert _ends(cfg.clip_query(before * 300 + key + kept, 1000))[1] == kept.strip()


def test_a_name_far_in_front_costs_nothing_of_a_message_in_one_line():
    """There the rest of the line is the rest of the message, and the question often stands at its end."""
    text = "Please look at this. The api_key: is set. " + "We moved the proxy and it answers slowly. " * 60 + "Why?"
    head, end = _ends(cfg.clip_query(text, 1000))
    assert "The api_key: is set. We moved" in head and len(head) > 690
    assert end.endswith("slowly. Why?") and len(end) > 270


def test_the_end_does_not_begin_inside_a_key_of_a_long_list():
    """The 512 characters of the line end inside the 13th of these 14 keys; the 14th is too far from the name."""
    keys = [f"ghp_{i:02d}" + "a1B2c3" * 5 + "Zk7q" for i in range(14)]
    text = "a log line\n" * 100 + "api_key: " + ", ".join(keys) + "\n"
    for more in range(0, 300, 7):
        _, end = _ends(cfg.clip_query(text + "x " * (more // 2) + "END", 1000))
        assert {word for word in end.replace(",", " ").split() if len(word) > 3} <= set(keys), end[:80]


def test_a_name_counts_wherever_its_word_begins():
    """The word that ends in the name can begin in front of the part of the text that is looked through."""
    kept = "\nand more" * 30 + "."
    kept = kept[-(285 - len("ry staple")) :]
    text = "a log line\n" * 100 + "-" * 5000 + "password: correct horse battery staple" + kept
    assert _ends(cfg.clip_query(text, 1000))[1] == kept.strip()


# -- a value that stands again without its name -----------------------------------

NAMED_ONCE = {
    "colon": "password: {}",
    "json": '{{"user": "x", "password": "{}"}}',
    "quotes": 'DB_PASSWORD="{}"',
    "low quotes": "password: „{}“",
    "sentence": "The new password: {} counts from today.",
    "end of a sentence": "It is secret = {}.",
    "next line": "client_secret:\n  {}",
    "url": "https://host.invalid/?client_secret={}&state=abc",
    "markup": "<p>password: {}</p>",
    "escaped": '{{"text":"password: {}\\nand more"}}',
    "cjk behind it": "password={}数据库abc服务器",
    "first of two": "api_key: {}, Qw8eR5tY2uI9",
    "second of two": "api_key: Qw8eR5tY2uI9, {}",
    "list over lines": "api_key: Qw8eR5tY2uI9,\n  {},\n  x",
    # glued to it
    "sentence mark": "The new password: {}!",
    "host": "password={}@db.host.invalid",
    "port": "password={}:5432",
    "path": "secret={}/v2/items",
    "fragment": "https://host.invalid/cb?api_key={}#top",
    "pipe": "echo PASSWORD={}|base64",
    "bracket": "(see password={})here",
    "link": "[password: {}](https://host.invalid/doc)",
    "fixed space": "password: {}\u00a0please",
    "thai": "password: {}\u0e23\u0e2b\u0e31\u0e2a",
    "user in front": "user/password: bob/{}",
    "scheme in front": "password: {{bcrypt}}{}",
    "name in front": "SECRET=password={}",
}
AGAIN = {
    "The login with {} still fails.": "The login with … still fails.",
    "„{}“ or ({})?": "… or (…)?",
    "https://bob:{}@host.invalid/x": "https://bob:…@host.invalid/x",
    "网络{}连接": "网络…连接",
}
SECRETS = {
    "random": "Zk7qX2mV9rT4bN8w",
    "words": "correcthorsebatterystaple",
    "short word": "wolkenburg",
    "short with a sign": "Berlin1!",
    "sign in front": "!Berlin1",
    "sign inside": "GzrkPGpPkM&zxBtespk",
    "sign early": "Zk7&qX2mV9rT4b",
    "sign late": "Zk7qX2mV9#T4b",
    "word first": "abcdef&Zk7qX2mV9",
    "weak word first": "letmein-letmein!7Q",
    "comma": "Zk7qX2mV9r,T4bN8wQ2sL",
    "space": "Zk7qX2mV9r T4bN8wQ2sL",
}


def _log(*places: tuple[int, str], base: str = "one more line of a log\n", around: str = "\n") -> str:
    """A text of 6000 characters with these parts in it, from the last place to the first."""
    text = (base * 1000)[:6000]
    for at, part in sorted(places, reverse=True):
        text = f"{text[:at]}{around}{part}{around}{text[at:]}"
    return text + "END"


def _pieces(value: str, text: str) -> list[str]:
    return [value[i : i + 8] for i in range(len(value) - 7) if value[i : i + 8] in text]


@pytest.mark.parametrize(
    ("named", "value"),
    [
        pytest.param(form, value, id=f"{f}-{v}")
        for f, form in NAMED_ONCE.items()
        for v, value in SECRETS.items()
        if (v in ("random", "space") or f in ("low quotes", "url", "host")) and (f, v) != ("list over lines", "space")
    ],
)
def test_a_value_is_taken_out_where_it_stands_again_without_its_name(named, value):
    """ctx raised the whole message for the name; the excerpt would hold the value at the default level."""
    secret = named.format(value)
    for form, left in AGAIN.items():
        again = form.replace("{}", value)
        # the cuts stand 712 characters behind the beginning and 285 in front of the end
        for at in [*range(708 - len(again), 716, 9), *range(5715, 5723 + len(again), 9), 30, 5800]:
            out = cfg.clip_query(_log((2000, secret), (at, again)), 1000)
            assert out.endswith("END") and not _pieces(value, out), out
        assert left.replace("…@", "…") in out.replace("„…“", "…").replace("…@", "…"), "only the value goes"


@pytest.mark.parametrize("value", SECRETS.values(), ids=SECRETS)
def test_a_value_is_taken_out_of_a_text_without_spaces(value):
    """There the word a cut goes through has no beginning and no end."""
    for at in [*range(708 - len(value), 716, 3), *range(5715, 5723 + len(value), 3)]:
        text = _log((2000, f"password={value}"), (at, value), base="数据库服务器", around="")
        assert not _pieces(value, cfg.clip_query(text, 1000)), at


@pytest.mark.parametrize(
    ("named", "again"),
    [
        ("password: incorrect", "Why does it say incorrect?"),
        ("password: incorrect password for bob", "Why incorrect password for eve?"),
        ("password: hunter2", "Is hunter2 too short?"),
        ("password: „falsch“", "Is it falsch?"),
        ("password: Sommer2024", "Is Sommer2024 too simple?"),
        ("password: ${DB_PASSWORD_PROD}", "Why is ${DB_PASSWORD_PROD} empty?"),
        ("secret: <value-of-the-vault>", "What is <value-of-the-vault>?"),
        ("https://host.invalid/?client_secret=required&user=bob17", "Is it required?"),
        ('{"password": "Zk7qX2mV9rT4bN8w", "database_host": "x"}', "Where is database_host set?"),
        ("password=Zk7qX2mV9rT4bN8w;Database_Name=x", "Where is Database_Name set?"),
        ("password: Zk7qX2mV9rT4bN8w", "Is api_key: Zk7qX2mV9rT4bN8w the same?"),
        ("password=Zk7qX2mV9rT4bN8w@db01.host.invalid", "Where is db01.host.invalid?"),
        ("password: 数据库服务器的状态检查日志", "Is 数据库服务器 down?"),
        ("secret: my-application-db", "Why does my-application-web not start?"),
        ('api_key = os.getenv("SOME_API_KEY")', 'Why is os.getenv("DB_HOST") None?'),
        ("password: Optional[str] = None", "What does Optional[int] mean?"),
        ("private_key: /etc/letsencrypt/live/x/privkey.pem", "Why does letsencrypt not renew?"),
    ],
    ids=[
        "plain word",
        "plain phrase",
        "short",
        "short in quotes",
        "weak password",
        "variable",
        "template",
        "plain part",
        "json key",
        "next field",
        "with a name",
        "host",
        "less than 8 characters of it",
        "resource name",
        "call",
        "type",
        "path",
    ],
)
def test_what_is_no_secret_for_ctx_stays_where_it_stands_again(named, again):
    """The line is the one ctx draws, or a question would lose its words."""
    assert again in cfg.clip_query(_log((2000, named), (5800, again)), 1000)


@pytest.mark.parametrize(
    ("named", "again", "left"),
    [
        ("password: authentication failed", "Why does authentication fail?", "Why does … fail?"),
        ("const secret = process.env.AUTH_SECRET;", "Why is process.env.AUTH_SECRET empty?", "Why is … empty?"),
        ("secret:\n  secretName: web-tls", "Which secretName is right?", "Which … is right?"),
    ],
    ids=["word", "code", "manifest"],
)
def test_what_ctx_takes_for_a_secret_costs_the_question_a_word(named, again, left):
    """README and changelog name this price."""
    assert f"\n{left}\n" in cfg.clip_query(_log((2000, named), (5800, again)), 1000)


def test_what_follows_a_value_goes_as_far_as_it_is_the_same():
    text = _log((2000, "password: Zk7qX2mV9r horse 2026 is new"), (5800, "Zk7qX2mV9r horse 2027 or Zk7qX2mV9r mule?"))
    assert "\n… 2027 or … mule?\n" in cfg.clip_query(text, 1000)


@pytest.mark.parametrize(
    ("named", "again", "left"),
    [
        ("api_key: sk-proj-aB3dE6fG…", "It is sk-proj-aB3dE6fG7hJ8kL9mN0 now", "It is … now"),
        ("api_key: sk-proj-aB3dE6- …", "It is sk-proj-aB3dE6-fG7hJ8kL9mN0 now", "It is … now"),
        ("password: Zk7qX2mV9rT4bN8w", "x=pw_Zk7qX2mV9rT4bN8w-end;", "x=…;"),
        ("password: 'Zk7qX2mV9r T4bN8w'", "aZk7qX2mV9r T4bN8wb, no", "…, no"),
        ("password: Qm8xZk3pLw", "cat /home/x/.config/Qm8xZk3pLw/state.json", "cat /home/x/.config/…/state.json"),
    ],
    ids=["shortened key", "shortened at a hyphen", "both sides", "two words", "path"],
)
def test_the_word_a_value_stands_in_goes_whole(named, again, left):
    assert f"\n{left}\n" in cfg.clip_query(_log((2000, named), (5800, again)), 1000)


@pytest.mark.parametrize("known", KNOWN_BY_FORM.values(), ids=KNOWN_BY_FORM)
def test_an_excerpt_ctx_still_raises_goes_out_as_it_is(known):
    """What is taken out can be all that ctx raises it for, and another secret would stay at the default level."""
    again = f"Zk7qX2mV9rT4bN8w and {known}"
    text = _log((2000, f"password: Zk7qX2mV9rT4bN8w\napi_key: {known[:16]}…"), (5900, again))
    assert f"\n{again}\n" in cfg.clip_query(text, 1000)


@pytest.mark.parametrize("unknown", NOT_KNOWN.values(), ids=NOT_KNOWN)
def test_a_value_beside_something_ctx_does_not_know_is_taken_out(unknown):
    text = _log((2000, "password: Zk7qX2mV9rT4bN8w"), (5900, f"Zk7qX2mV9rT4bN8w and {unknown}"))
    assert f"\n… and {unknown}\n" in cfg.clip_query(text, 1000)


@pytest.mark.parametrize(
    ("named", "again"),
    [
        ("password: db-password", "db-password: Qw8eR5tY2uI9oP3a"),
        ("api_key: Zk7qX2mV9rT4b, password: Qw8eR5tY2uI9", "Zk7qX2mV9rT4b, password: Hn4bG7vF2cD8xS1z"),
        ("password: secret=Zk7qX2mV", "client_secret=Zk7qX2mV!Hn4bG7vF"),
    ],
    ids=["the value is a name", "behind the value", "the value begins in a name"],
)
def test_a_name_is_not_taken_from_its_value(named, again):
    assert f"\n{again}\n" in cfg.clip_query(_log((2000, named), (5800, again)), 1000)


def test_a_value_that_stands_again_inside_what_is_read_as_its_end():
    """Without white space 512 characters are read as the value: here up to the middle of its second place."""
    value, base = "Zk7qX2mV9#T4bN8wQ2sL", "数据库服务器的状态检查网络连接" * 60
    text = base[:720] + f"password={value}" + base[:483] + value + base[:274]
    assert text.rindex(value) < len(text) - 285 < text.rindex(value) + 12, "the cut goes through the second place"
    assert not _pieces(value, cfg.clip_query(text, 1000))


def test_a_name_inside_a_value_is_seen():
    """Without white space the value behind one name goes on over the next name."""
    value = "Zk7qX2mV9rT4b"
    places = (1800, "api_key=Qw8eR5tY2uI9"), (2000, f"password={value}"), (5800, value)
    assert not _pieces(value, cfg.clip_query(_log(*places, base="数据库服务器", around=""), 1000))


def test_a_value_without_a_digit_behind_another_word():
    out = cfg.clip_query(_log((2000, "user/password: bob/ovuFqMeUmRzJc"), (5800, "Is ovuFqMeUmRzJc right?")), 1000)
    assert "\nIs … right?\n" in out


@pytest.mark.parametrize(
    ("named", "value"),
    [
        ("The new password: Sommer2024!", "Sommer2024"),
        ("https://host.invalid/?password=Sommer2024&next=%2Fhome", "Sommer2024"),
        ("password: Hallo123!x", "Hallo123"),
    ],
    ids=["mark", "url", "8 characters"],
)
def test_a_weak_value_ctx_knows_only_with_what_is_glued_to_it(named, value):
    assert cfg._is_secret(CTX_NAMED_VALUE.search(named)[1]) and not cfg._is_secret(value)
    assert "\nIs … too weak?\n" in cfg.clip_query(_log((2000, named), (5800, f"Is {value} too weak?")), 1000)


def test_a_list_goes_on_behind_a_long_value():
    first = "sk-" + "Zk7qX2mV9r" * 12
    out = cfg.clip_query(_log((2000, f"API_KEY={first},Qw8eR5tY2uI9"), (5800, "Is Qw8eR5tY2uI9 in use?")), 1000)
    assert "\nIs … in use?\n" in out


def test_a_value_on_the_next_line_of_a_list_goes_without_its_line():
    """The cut of the end leaves out the line of the name."""
    out = cfg.clip_query(_log((5775, "api_key: Qw8eR5tY2uI9,\n  Zk7qX2mV9rT4b, and why does it fail?")), 1000)
    assert "Qw8eR5tY2uI9" not in out and "\n…, and why does it fail?\n" in out


def test_values_that_stand_again_in_another_order():
    named, again = "password: Zk7qX2mV9rT4b\napi_key: Qw8eR5tY2uI9", "First Qw8eR5tY2uI9, then Zk7qX2mV9rT4b"
    for at in (30, 5800):
        assert "\nFirst …, then …\n" in cfg.clip_query(_log((2000, named), (at, again)), 1000)


def test_a_long_value_that_reaches_over_the_cut_of_the_end():
    """It begins 3000 characters in front of the cut."""
    value = " ".join(f"Zk7qX2mV{i:03}" for i in range(260))
    text = _log((30, f"password: '{value}'"), (5800, value))
    assert text.rindex(value) < len(text) - 3000 and text.rindex(value) + len(value) > len(text) - 285
    out = cfg.clip_query(text, 1000)
    assert "Zk7qX2mV" not in out and out.endswith("END")


def test_a_lone_surrogate_in_a_value():
    out = cfg.clip_query(_log((2000, "password: Zk7qX2\ud800mV9rT4b"), (5800, "Is Zk7qX2\ud800mV9rT4b fine?")), 1000)
    assert "\nIs … fine?\n" in out


def test_each_place_with_a_name_is_compared():
    """The value is known from the place where it stands whole."""
    named = "password: Zk7qX2mV9r is old\npassword: 'Zk7qX2mV9r T4bN8wQ2sL'"
    out = cfg.clip_query(_log((2000, named), (5800, "It was Zk7qX2mV9r T4bN8wQ2sL before")), 1000)
    assert "\nIt was … before\n" in out


def test_a_value_of_signs_only_is_looked_for_as_it_stands():
    out = cfg.clip_query(_log((2000, "password: §$%!&/()=?+*#"), (5800, "Is §$%!&/()=?+*# too hard to type?")), 1000)
    assert "\nIs … too hard to type?\n" in out


def test_random_values_do_not_stand_again_in_the_excerpt():
    letters = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
    rng = random.Random(951)  # noqa: S311 - a seeded test sample, not a secret
    named, tested = [*NAMED_ONCE.values()], 0
    for _ in range(1500):
        value = "".join(rng.choices(letters, k=9) + rng.choices(letters + "!#$%&*+-./<>?@^_|~, ", k=rng.randint(3, 9)))
        value += "7Q"
        form = rng.choice(named)
        if not cfg._is_secret(re.split("[ ,]", value)[0]) or (
            form == NAMED_ONCE["list over lines"] and {*" ,"} & {*value}
        ):
            continue
        secret, again = form.format(value), rng.choice([*AGAIN]).replace("{}", value)
        text, limit = _log((rng.randrange(6000), secret), (rng.randrange(6000), again)), rng.choice((200, 1000, 2500))
        out = cfg.clip_query(text, limit)
        tested += bool(_pieces(value, text[: limit * 5 // 7] + text[-limit * 2 // 7 :]))
        assert not _pieces(value, out) or cfg._is_raised(out), (secret, again, out)
    assert tested > 300, "values in the kept parts are met"


def test_an_excerpt_without_a_word_is_none():
    key, value = PEM + "\n-----END PRIVATE KEY-----", "Zk7qX2mV9rT4bN8w"
    assert cfg.clip_query(f"{value}\n{JWT * 9}\npassword: {value}\n{key[:-26]}\n{value}", 1000) == ""


def test_a_text_without_spaces_keeps_its_end():
    text = "数据库服务器" * 500 + " port:" + "网络连接状态" * 60
    assert cfg.clip_query(text, 1000).endswith(text[-280:]), "the text behind the colon is no value"


@pytest.mark.parametrize("limit", [1, 2, 3, 4, 999, 1700, 2500])
def test_a_text_without_white_space_keeps_the_limit(limit):
    out = cfg.clip_query("A" * 50_000, limit)
    assert len(out) == limit and out.startswith("A")


def test_a_short_end_of_one_run_is_left_out():
    """With a small limit the whole end can be the last piece of a key."""
    assert _ends(cfg.clip_query("A" * 50_000, 200)) == ["A" * 140, ""]


@pytest.mark.parametrize("char", ["a", "ä", "漢", "🧠"])
def test_every_limit_the_setting_takes_stays_below_ctx_limit(char, tmp_path):
    for limit in (cfg.DEFAULT_PREFETCH_QUERY_CHARS, _setting(tmp_path, 10**9)):
        assert len(cfg.clip_query(char * 50_000, limit).encode("utf-8")) <= CTX_MAX_QUERY_BYTES


# -- the setting -----------------------------------------------------------------


@pytest.mark.parametrize(
    ("value", "expected"),
    [
        (800, 800),
        ("900", 900),
        (0, 0),
        (-5, 0),
        (50, 200),
        (99_999, 2500),
        ("many", 1000),
        ([], 1000),
        (None, 1000),
        (True, 1000),
        (False, 0),
    ],
)
def test_the_setting_is_clamped(tmp_path, value, expected):
    assert _setting(tmp_path, value) == expected


def test_the_setting_in_the_config_yaml_section(tmp_path):
    overlay = cfg.overlay_from_umbrella({"memory": True, "prefetch_query_chars": 400})
    assert cfg.load_ctx_config(str(tmp_path), overlay=overlay)["prefetch_query_chars"] == 400


def test_the_default(tmp_path):
    assert cfg.load_ctx_config(str(tmp_path))["prefetch_query_chars"] == cfg.DEFAULT_PREFETCH_QUERY_CHARS == 1000
