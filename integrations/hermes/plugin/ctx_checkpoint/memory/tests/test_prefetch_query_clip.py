"""The recall of a long turn: its beginning and its end are searched, not the whole message.

ctx refuses a query over 10 KB with HTTP 400 (``go/internal/handler/query.go``), and below that its embedding, its
full-text ranking and its model calls take longer with the text, while Hermes waits 8 s for ``prefetch()``.
"""

from __future__ import annotations

import json
import random
import re
import time
from pathlib import Path

import pytest

from ctx_plugin import checkpoint as _cp
from ctx_plugin import config as cfg
from ctx_plugin.client import CtxApiError
from ctx_plugin.config import INSIGHT_TYPE, SESSION_DIGEST_TYPE
from ctx_plugin.mcp_client import McpClient

CTX_MAX_QUERY_BYTES = 10 * 1024
VALUE = "Zk7qX2mV9rT4bN8w"  # made up, as every value here
LONG = "BEGIN Please check the reverse proxy. " + "A log line that says nothing. " * 700 + "Why is port 8443 mute? END"
KNOWLEDGE = {"id": "k1", "title": "Reverse proxy", "category": "infrastructure", "content": "Port 8443 is the proxy's."}


def _clipped(text: str) -> bool:
    return len(text) <= cfg.DEFAULT_PREFETCH_QUERY_CHARS and text.startswith("BEGIN") and text.endswith("END")


def _log(*places: tuple[int, str]) -> str:
    """A log of 6000 characters with ``(at, line)`` in it, each in a line of its own. At a limit of 1000 the first 687
    characters and the last 274 are sure to be kept."""
    text = ("one more line of a log\n" * 270)[:6000] + "\nEND"
    for at, line in sorted(places, reverse=True):
        text = f"{text[:at]}\n{line}\n{text[at:]}"
    return text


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


def test_the_recall_of_a_turn_with_a_password_carries_the_line(make_provider):
    turn = f"{LONG[:6000]} password: {VALUE} {LONG[6000:]}"
    p, c = make_provider()
    p.prefetch(turn)
    asked: list[str] = []
    p._recall(turn, McpClient(lambda _, args, **__: asked.append(args["question"]) or "{}"), within_host_wait=True)
    assert [c.reads[0][1]] == asked and cfg._RAISED_GAP in asked[0] and _clipped(asked[0])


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


def test_a_word_longer_than_the_room_is_cut_instead_of_dropped():
    """The only boundaries are far from the two cuts: giving up everything behind them would leave next to nothing."""
    out = cfg.clip_query("first " + "X" * 50_000 + " last", 1000)
    head, tail = out.split("\n…\n")
    assert head.startswith("first X") and tail.endswith("X last") and len(out) == 1000


@pytest.mark.parametrize("limit", [1, 2, 3, 4, 5, 200, 201, 999, 1700, 2500])
def test_a_text_without_white_space_keeps_the_limit(limit):
    out = cfg.clip_query("A" * 50_000, limit)
    assert len(out) == limit and out.startswith("A")


@pytest.mark.parametrize("char", ["a", "ä", "漢", "🧠"])
def test_every_limit_the_setting_takes_stays_below_ctx_limit(char, tmp_path):
    for limit in (cfg.DEFAULT_PREFETCH_QUERY_CHARS, _setting(tmp_path, 10**9)):
        assert len(cfg.clip_query(char * 50_000, limit).encode("utf-8")) <= CTX_MAX_QUERY_BYTES


# -- a turn that holds a credential ------------------------------------------------

# The code of ``Scan`` (go/internal/sensitivity) without its comments. When this test turns red, ctx judges a text in
# another way than before: ``_is_raised`` in config.py has to follow, then this copy.
SCAN = """
base64MinLen = 32
base64MinEntropy = 4.5
assignMinLen = 8
assignMinEntropy = 3.0
const hashLabelWindow = 32
func hexBlobUnlabelled(content string) bool {
    for _, loc := range reHexBlob.FindAllStringIndex(content, -1) {
        start := max(loc[0]-hashLabelWindow, 0)
        if !reHashLabel.MatchString(content[start:loc[0]]) {
            return true
        }
    }
    return false
}
func placeholderValue(v string) bool {
    lv := strings.ToLower(strings.Trim(v, "<>{}[]()"))
    switch lv {
    case "changeme", "password", "secret", "example", "redacted", "your_token",
        "your-token", "yourtoken", "todo", "none", "null", "xxxxxxxx":
        return true
    }
    if strings.HasPrefix(v, "$") || strings.HasPrefix(v, "{{") || strings.HasPrefix(v, "<") ||
        strings.HasPrefix(lv, "your") || strings.HasSuffix(lv, "_here") ||
        strings.Trim(lv, "x") == "" || strings.Trim(lv, "*") == "" ||
        strings.Trim(lv, ".") == "" {
        return true
    }
    return false
}
func Scan(content string) (Match, bool) {
    if loc := reAWSKey.FindString(content); loc != "" {
        return Match{Kind: "aws-key", Reason: "AWS access key id pattern"}, true
    }
    if rePEMPrivate.MatchString(content) {
        return Match{Kind: "pem-private-key", Reason: "PEM private key header"}, true
    }
    if reJWT.MatchString(content) {
        return Match{Kind: "jwt", Reason: "JWT (three base64url segments)"}, true
    }
    if reTokenPrefix.MatchString(content) {
        return Match{Kind: "token-prefix", Reason: "vendor API token prefix"}, true
    }
    for _, m := range reAssign.FindAllStringSubmatch(content, -1) {
        v := m[1]
        if len(v) >= assignMinLen && !placeholderValue(v) && shannonEntropy(v) >= assignMinEntropy {
            return Match{Kind: "secret-assignment", Reason: "high-entropy secret assignment"}, true
        }
    }
    for _, blob := range reBase64Blob.FindAllString(content, -1) {
        if len(blob) >= base64MinLen && shannonEntropy(blob) >= base64MinEntropy {
            return Match{Kind: KindBase64Blob, Reason: "high-entropy base64 blob"}, true
        }
    }
    if hexBlobUnlabelled(content) {
        return Match{Kind: KindHexBlob, Reason: "long hex blob (>=64 chars)"}, true
    }
    return Match{}, false
}
func shannonEntropy(s string) float64 {
    if s == "" {
        return 0
    }
    var freq [256]int
    n := 0
    for i := 0; i < len(s); i++ {
        freq[s[i]]++
        n++
    }
    entropy := 0.0
    for _, c := range freq {
        if c == 0 {
            continue
        }
        p := float64(c) / float64(n)
        entropy -= p * math.Log2(p)
    }
    return entropy
}
"""


GO_STRING = r'"(?:[^"\\\n]|\\.)*"|`[^`\n]*`'


def _scan_source() -> str:
    root = next((p for p in Path(__file__).resolve().parents if (p / "go" / "go.mod").is_file()), None)
    if root is None:
        pytest.skip("ctx's own rules: only in a checkout of ctx")
    folder = root / "go" / "internal" / "sensitivity"
    source = "\n".join((folder / name).read_text(encoding="utf-8") for name in ("sensitivity.go", "entropy.go"))
    return re.sub(rf'(?m)^((?:[^"`/\n]|/(?!/)|{GO_STRING})*)//.*$', r"\1", source)


def _lines(code: str) -> list[str]:
    return [" ".join(line.split()) for line in code.splitlines() if line.strip()]


def test_ctx_judges_a_text_as_it_did():
    source, copy = "\n".join(_lines(_scan_source())), _lines(SCAN)
    first = next(i for i, line in enumerate(copy) if line.startswith("func "))
    assert [line for line in copy[:first] if line not in source.splitlines()] == []
    for function in re.split(r"\n(?=func )", "\n".join(copy[first:])):
        assert function in source


def test_the_patterns_and_limits_are_those_of_ctx():
    go = {}
    for name, code in re.findall(rf"(re\w+)\s*= regexp\.MustCompile\(((?:\s|\+|{GO_STRING})+)\)", _scan_source()):
        strings = re.findall(GO_STRING, code)
        go[name] = "".join(text[1:-1] if text[0] == "`" else json.loads(text) for text in strings)
    copy = {
        "reJWT": cfg._JWT_RE,
        "reAssign": cfg._NAMED_VALUE_RE,
        "reBase64Blob": cfg._BASE64_BLOB_RE,
        "reHexBlob": cfg._HEX_BLOB_RE,
        "reHashLabel": cfg._HASH_LABEL_RE,
    }
    for name, pattern in copy.items():  # with Go's shorthands: Python's take more characters
        text = pattern.pattern.replace(f"[{cfg._SPACE}]", r"\s").replace(cfg._SPACE, r"\s")
        copy[name] = text.replace("[0-9]{3}", r"\d{3}").replace('\\"', '"')
    copy["reJWT"] = copy["reJWT"].replace("(", "").replace(")?", "")
    forms = "|".join(go.pop(name) for name in ("reAWSKey", "rePEMPrivate", "reTokenPrefix"))
    assert go == copy and forms == cfg._KNOWN_FORM_RE.pattern
    assert _lines(SCAN)[:5] == [
        "base64MinLen = 32",
        f"base64MinEntropy = {cfg._BASE64_MIN_ENTROPY}",
        f"assignMinLen = {cfg._VALUE_MIN_LEN}",
        f"assignMinEntropy = {cfg._VALUE_MIN_ENTROPY}",
        f"const hashLabelWindow = {cfg._HASH_LABEL_WINDOW}",
    ]
    listed = SCAN.partition("switch lv {")[2].partition("return true")[0]
    assert tuple(re.findall(r'"([^"]+)"', listed)) == cfg._PLACEHOLDERS


# put together here: as one string a push to GitHub would be blocked
RAISED = {
    "aws key": "AKIA" + "Z" * 16,
    "private key": "-----BEGIN RSA PRIVATE" + " KEY-----",
    "private key without its kind": "-----BEGIN PRIVATE" + " KEY-----",
    "github token": "ghp_" + "a1B2" * 9,
    "openai token": "sk-" + "b" * 28,
    "jwt": ".".join(("eyJ" + "a" * 12, "eyJ" + "b" * 14, "c" * 20)),
    "jwt behind a hyphen": "x-" + ".".join(("eyJ" + "a" * 12 + "-eyJ" + "a" * 9, "eyJ" + "b" * 14, "c" * 20)),
    "jwt behind the beginning of one": "eyJ"
    + "c" * 12
    + " "
    + ".".join(("eyJ" + "a" * 12, "eyJ" + "b" * 14, "c" * 20)),
    "base64": "aB3xK9mP2qR7vT5wZ1nL" + "8jH4gF6dS0cVeY2uI4oP",
    "hex": "0123456789abcdef" * 4,
    "hex 33 bytes behind a label": "\u017fha256:" + " " * 25 + "0123456789abcdef" * 4,
    "hex behind a label with a dotless i": "d\u0131gest: " + "0123456789abcdef" * 4,
    "name": f"DB_PASSWORD={VALUE}",
    "folded name": f"api_\u212aey: {VALUE}",
    "vertical tab in the value": "PASSWORD:aaaaaa\v/Xk9mQ2vL",
    "bytes, not characters": "password: 数据库服",
    "dotless i in the value": "password: cad\u0141\u0131e",
}
NOT_RAISED = {
    "prose": "The secret is stored; the api_key_ref names a secret, never the value.",
    "git sha": "rev " + "a1b2" * 10,
    "low entropy": "password=aaaaaaaa",
    "seven bytes": "password: abcdefg",
    "word": "set password = changeme in the example",
    "word in brackets": "secret: ([{redacted}])",
    "word in capitals": "secret: ([{REDACTED}])",
    "x in brackets": "secret: ([{<x>}])",
    "stars in brackets": "password: ([{<**>}])",
    "dots in brackets": "password: ([{<..>}])",
    "template": "api_key: <value-of-the-vault>",
    "variable": "export API_KEY=${CTX_ADMIN_KEY}",
    "braces": "api_key={{vault_admin_key}}",
    "your": "api_key: your-token-goes-in",
    "here": "api_key: (put_the_token_here)",
    "sha256": "SHA256: " + "0123456789abcdef" * 4,
    "digest": "image digest = '" + "0123456789abcdef" * 4,
    "folded label": "\u017fha256: " + "0123456789abcdef" * 4,
    "hex 32 bytes behind a label": "\u017fha256:" + " " * 24 + "0123456789abcdef" * 4,
    "one letter": "x" * 60,
    "weak base64": "ab/" * 20,
    "vertical tab behind the name": "access_token\v:0123456789",
    "dotless i in the name": f"ap\u0131_key: {VALUE}",
    "dotted capital i in the value": "password: ć\u010c\u01300ċ\u0108ĉčc",
    "lone surrogates": "secret=a\ud800b\udc00c\ud801d",
    "the gap of other turns": "\n…\n",
}


@pytest.mark.parametrize("text", RAISED.values(), ids=RAISED)
def test_a_text_ctx_raises(text):
    assert cfg._is_raised(f"one {text} two")


@pytest.mark.parametrize("text", NOT_RAISED.values(), ids=NOT_RAISED)
def test_a_text_ctx_does_not_raise(text):
    assert not cfg._is_raised(f"one {text} two")


def test_a_long_run_is_read_once():
    """Some 20 ms, and seconds with Go's pattern for a JWT, which Python would begin anew at each part."""
    started = time.perf_counter()
    assert not cfg._is_raised("eyJaaaaaaaa-" * 25_000)
    assert time.perf_counter() - started < 1


# ways to write a value at its name, and to write it again
WRITTEN = (
    *("password: {}", '{{"user": "x", "api_key": "{}"}}', "private_key:\n  {}", "The password: {} is refused, why?"),
    *("DB_SECRET=postgres://app:{}@db.host.invalid/prod", "secret: kv/prod/app/{}", "password: admin/{}"),
    *("password: user2024/{}", "secret: {}-old", "secret: _{}_", "secret: {}(new)", "api_key: Qw8eR5tY2uI9, {}"),
    *(
        'password: "Qw8eR5tY2uI9\n  and {}"',
        "secret: Qw8eR5tY2uI9\\\n  {}",
        "password: Qw8eR5tY2uI9 " + "x " * 300 + "{}",
    ),
)
AGAIN = (
    "The login with {} still fails.",
    "https://bob:{}@host.invalid/x",
    "网络{}连接",
    "x={};",
    "{}-new",
    "pw_{}_end",
)


@pytest.mark.parametrize("value", [VALUE, "correcthorsebattery"], ids=["random", "small letters"])
@pytest.mark.parametrize("written", WRITTEN)
def test_a_value_in_the_excerpt_goes_out_at_the_level_of_the_turn(written, value):
    """ctx knows it by the name in the part that is left out. The excerpt loses no word for that."""
    for again in (form.replace("{}", value) for form in AGAIN):
        for at in (300, 5900):
            out = cfg.clip_query(_log((2000, written.format(value)), (at, again)), 1000)
            assert f"\n{again}\n" in out and cfg._RAISED_GAP in out and cfg._is_raised(out) and len(out) <= 1000


@pytest.mark.parametrize("secret", [*RAISED.values(), *(form.format(VALUE) for form in WRITTEN)])
def test_a_cut_through_a_credential(secret):
    for limit in (200, 1000):
        head = (limit - len(cfg._RAISED_GAP)) * 5 // 7
        for cut in (head, 6004 - (limit - len(cfg._RAISED_GAP) - head)):
            for at in range(cut - len(secret) - 2, cut + 2, 3):
                assert cfg._is_raised(cfg.clip_query(_log((max(at, 0), secret)), limit))


@pytest.mark.parametrize(
    "end", ["secret:", 'password="', "auth_token =", "secret=$", "api_key: <", "secret={{", "eyJ", "-"]
)
def test_nothing_in_front_of_the_line_hides_it(end):
    assert not cfg._is_raised(end) and cfg._is_raised(f"{end}{cfg._RAISED_GAP}{end}")


@pytest.mark.parametrize("text", NOT_RAISED.values(), ids=NOT_RAISED)
def test_a_turn_ctx_does_not_raise_carries_no_line(text):
    assert cfg._RAISED_GAP not in cfg.clip_query(_log((2000, text), (5900, text)), 1000)


def test_what_ctx_raises_as_a_whole_it_raises_as_an_excerpt():
    rng = random.Random(951)  # noqa: S311 - a seeded test sample, not a secret
    signs = [*"!#$%&*+-./<>?@^_|~:;=()[]{}\"'`,\\", " ", " ", "\n", "…", "数", "\u00a0", "\v", "İ", "ſ", "\ud800"]
    words = [
        "password",
        "SECRET",
        "api-key",
        "auth_token",
        "sha256",
        "eyJ",
        "changeme",
        "log",
        "line",
        VALUE,
        VALUE[:6],
    ]
    raised = 0
    for _ in range(4000):
        few = rng.choices([*words, *RAISED.values()], k=4)
        text = "".join(rng.choice(rng.choice((few, signs, words))) for _ in range(rng.choice((60, 300, 900))))
        for limit in (200, 1000):
            out = cfg.clip_query(text, limit)
            assert len(out) <= limit
            raised += cfg._is_raised(text) and out != text.strip()
            assert cfg._is_raised(out) or not cfg._is_raised(text), (text, out)
    assert raised > 1000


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
