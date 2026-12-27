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


def test_a_turn_that_is_one_long_secret_is_not_searched_for(make_provider):
    p, c = make_provider()
    assert p.prefetch(JWT * 3) == "" and c.reads == []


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


def test_a_sentence_without_spaces_at_either_end_is_no_word():
    text = "数据库服务器的状态检查" * 20 + "\n" + "a log line\n" * 100 + "网络连接为什么失败" * 25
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


def test_no_cut_goes_through_the_line_of_a_name_ctx_knows():
    """Random texts of names, signs, quotation marks and values, judged by ctx's pattern instead of by examples."""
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


def test_the_names_are_those_ctx_knows():
    """A name ctx learns has to come into the plugin's list as well, or its value can stay without it."""
    names = CTX_NAMED_VALUE.pattern.removeprefix("(?i)(?:").partition(")")[0]
    assert f"(?iu:{names})" in cfg._SECRET_RE.pattern, "u: Go's (?i) takes ſ for s as well"
    root = next((p for p in Path(__file__).resolve().parents if (p / "go" / "go.mod").is_file()), None)
    if root is None:
        pytest.skip("ctx's own list: only in a checkout of ctx")
    scan = (root / "go" / "internal" / "sensitivity" / "sensitivity.go").read_text(encoding="utf-8")
    assert f"`{CTX_NAMED_VALUE.pattern}`" in scan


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
    """The 512 characters of the line end inside the 13th of these 14 keys."""
    keys = [f"ghp_{i:02d}" + "a1B2c3" * 5 + "Zk7q" for i in range(14)]
    text = "a log line\n" * 100 + "api_key: " + ", ".join(keys) + "\n"
    seen = set()
    for more in range(0, 300, 7):
        _, end = _ends(cfg.clip_query(text + "x " * (more // 2) + "END", 1000))
        words = {word for word in end.replace(",", " ").split() if len(word) > 3}
        assert words <= set(keys), end[:80]
        seen.add(len(words))
    assert seen >= {0, 1}, "with the 14th key and without"


def test_a_name_counts_wherever_its_word_begins():
    """The word that ends in the name can begin in front of the part of the text that is looked through."""
    kept = "\nand more" * 30 + "."
    kept = kept[-(285 - len("ry staple")) :]
    text = "a log line\n" * 100 + "-" * 5000 + "password: correct horse battery staple" + kept
    assert _ends(cfg.clip_query(text, 1000))[1] == kept.strip()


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
