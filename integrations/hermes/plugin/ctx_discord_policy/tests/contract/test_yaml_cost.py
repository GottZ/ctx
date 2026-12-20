"""4.2.6 against Hermes' own YAML loader: what the look passes costs the loader no more than its size and its values
(#738 point 2, as a class).

The review of 4.2.5 found one YAML scalar within every bound of the look that cost Hermes' loader seconds: a YAML 1.1
sexagesimal integer of many parts in ``status_phrases.yaml`` (524 313 bytes: 3.8 to 8.5 s in every routed turn),
which ruamel computes part by part with a growing base. The class: which scalar forms cost the loader more than linear
time (by either parser it loads with), and what the YAML Hermes loads in every routed turn costs together. The first
test times each form of the measured family at two sizes the look passes, against Hermes' ``hermes_yaml.safe_load`` (C
parser, the pure one where C raises) and ruamel's pure parser alone, and fails where a loader's time grows faster than
the size; the second counts what Hermes loads for a turn.
"""

from __future__ import annotations

import time

import pytest

KIB = 1024


@pytest.fixture
def api(hermes):
    from contract.test_without_plugin import _forget_plugin_modules
    from dsp import hermes_api

    yield hermes_api
    _forget_plugin_modules()


def _forms(n: int) -> dict[str, str]:
    """One document of about ``n`` bytes for each scalar form measured for #738 (one value of that form, or as many as
    the bytes hold where the form is a count: keys, anchors, merges)."""
    anchors = max(1, n // 40)
    return {
        "sexagesimal int": "x: 1" + ":00" * (n // 3) + "\n",
        "sexagesimal int, 59s": "x: 1" + ":59" * (n // 3) + "\n",
        "sexagesimal int, explicit tag": "x: !!int 1" + ":00" * (n // 3) + "\n",
        "sexagesimal int, quoted with a tag": 'x: !!int "1' + ":00" * (n // 3) + '"\n',
        "sexagesimal int, tag, a sign in each part": "x: !!int 1" + ":+0" * (n // 3) + "\n",
        "sexagesimal int, tag, a space in each part": 'x: !!int "1' + ": 0" * (n // 3) + '"\n',
        "sexagesimal int, tag, Arabic-Indic digits": "x: !!int 1" + ":\u0660" * (n // 3) + "\n",
        "sexagesimal int, verbatim tag": "x: !<tag:yaml.org,2002:int> 1" + ":00" * (n // 3) + "\n",
        "sexagesimal float": "x: 1" + ":00" * (n // 3) + ".5\n",
        "decimal int": "x: " + "9" * min(n, 4000) + "\n",
        "binary int": "x: 0b" + "1" * n + "\n",
        "octal int": "x: 0" + "7" * n + "\n",
        "hex int": "x: 0x" + "f" * n + "\n",
        "float, long fraction": "x: 1." + "5" * n + "\n",
        "float, underscores": "x: 1." + "_5" * (n // 2) + "\n",
        "timestamp, long fraction": "x: 2001-12-14t21:59:43." + "1" * n + "\n",
        "binary": "x: !!binary " + "QUJD" * (n // 4) + "\n",
        "many merge keys": "".join(f"a{i}: &a{i} {{k{i}: 1}}\n" for i in range(anchors))
        + "m:\n  <<: [" + ", ".join(f"*a{i}" for i in range(anchors)) + "]\n",
        "plain, folded lines": "x: a\n" + "  b\n" * (n // 4),
        "double quoted, escapes": 'x: "' + "\\x41" * (n // 4) + '"\n',
        "block literal": "x: |\n" + "  a\n" * (n // 4),
        "comment": "x: 1 #" + "c" * n + "\n",
        # keys Hermes reads as numbers with one hash (the hash of a number is not salted): every multiple of 2**61 - 1
        "int keys of one hash": "x: {" + ", ".join(f"{((1 << 61) - 1) * i}: 1" for i in range(1, n // 22)) + "}\n",
    }


def _values(text: str) -> int:
    """The nodes Hermes' loader reads for ``text`` (each mapping, list and scalar; an alias once), by ruamel's events,
    up to where its parser stops at an error: what its cost per value is counted on."""
    from ruamel.yaml import YAML

    parser = YAML(typ="safe", pure=True)
    parser.version = (1, 1)
    count = 0
    try:
        for event in parser.parse(text):
            count += type(event).__name__ in ("ScalarEvent", "MappingStartEvent", "SequenceStartEvent")
    except Exception:  # noqa: BLE001 -- Hermes' loader reads as far, then fails
        pass
    return count


def _once(load, text: str) -> float:
    started = time.perf_counter()
    try:
        load(text)
    except Exception:  # noqa: BLE001 -- the cost of a load that fails is a cost too
        pass
    return time.perf_counter() - started


def _growth(load, small: str, large: str, runs: int = 5) -> tuple[float, float]:
    """``(the shortest load of small, the shortest load of large)`` of ``runs`` each, taken in turns (a busy moment of
    the host lands on both sizes alike, and the shortest of each is the load's own time); the large one stops early
    where it took a second or more."""
    best_small = best_large = None
    for _ in range(runs):
        took = _once(load, small)
        best_small = took if best_small is None else min(best_small, took)
        took = _once(load, large)
        best_large = took if best_large is None else min(best_large, took)
        if best_large >= 1.0:
            break
    return best_small, best_large


def _loaders():
    import hermes_yaml
    from ruamel.yaml import YAML

    def pure(text):
        parser = YAML(typ="safe", pure=True)
        parser.version = (1, 1)
        return parser.load(text)
    return {"hermes": hermes_yaml.safe_load, "pure": pure}


# Two sizes 8 times apart, the larger within what the look lets Hermes load in a turn (HOME_TURN_BYTES, 128 KiB): a
# load whose time is linear in the size takes about 8 times as long at the larger one, one that is quadratic about 64
# times. The bound sits between (8 ** 1.5). The smaller size is 15 KiB, not 7.5: the class review of 4.2.6 saw a load
# of 7.5 KiB take 5 ms, and one slow run of the larger size under load failed a linear form (``comment``, 58 times);
# each size is now the shortest of five loads taken in turns, the smaller one counted as at least 3 ms, and a form over
# the bound is measured once more before it counts.
SMALL, LARGE = 15 * KIB, 120 * KIB
GROWTH = 22
FLOOR = 0.003


def test_red_no_yaml_document_the_look_passes_costs_hermes_loader_more_than_its_size(api, tmp_path):
    """Each form of the family at 15 KiB and at 120 KiB, placed where Hermes reads it in every routed turn
    (``status_phrases.yaml``): where the look passes both, the time of each loader (Hermes' ``safe_load``, ruamel's pure
    parser alone) at the larger size stays within 22 times its time at the smaller one (linear: 8 times). A form whose
    cost grows faster than its size stands out by far: on 4.2.5 the look passed 512 KiB of ``1:00:00…``, which took
    Hermes' loader about 16 s. Red on 4.2.5: the sexagesimal integers in every spelling, int keys of one hash."""
    loaders = _loaders()
    small, large = _forms(SMALL), _forms(LARGE)
    over = []
    for form in small:
        passed = True
        for size, text in ((SMALL, small[form]), (LARGE, large[form])):
            home = tmp_path / f"{form.replace(' ', '_').replace(',', '')}-{size}"
            home.mkdir()
            (home / "status_phrases.yaml").write_text(text, encoding="utf-8")
            passed = passed and not api.home_unreadable(home)
        if not passed:
            continue                         # refused by the look: Hermes is never asked to load it for a member
        for name, load in loaders.items():
            before, after = _growth(load, small[form], large[form])
            if after > GROWTH * max(before, FLOOR):
                again = _growth(load, small[form], large[form])           # once more: a busy host, not the form?
                before, after = min(before, again[0]), min(after, again[1])
            if after > GROWTH * max(before, FLOOR):
                over.append((form, name, round(before, 4), round(after, 3)))
    assert not over, over


@pytest.mark.parametrize("closed", [True, False])
def test_red_the_yaml_hermes_loads_in_a_members_turn_is_bounded_in_values_together(api, tmp_path, monkeypatch, closed):
    """Hermes loads every status phrase file of a member's home in every routed turn
    (``gateway/status_phrases.py:resolve_status_phrase_catalog``), each with its loader, at a cost per value: three
    files of 9 000 values each, each within the bound of one document, cost a turn three times one. If the look passes
    such a home, the YAML Hermes loaded for the turn holds at most 20 000 values (with ``config.yaml``). The same for
    files without their closing bracket, which Hermes' loader reads to the end before it fails (the independent review
    of 4.2.6: they counted 0). Red on 4.2.5: the look passed 27 000 values in three files."""
    from gateway import status_phrases
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    home = tmp_path / "members"
    (home / "status_phrases").mkdir(parents=True)
    for number in range(3):
        (home / "status_phrases" / f"p{number}.yaml").write_text(
            "thinking: [" + ", ".join(f"p{i}" for i in range(8_998)) + ("]\n" if closed else "\n"), encoding="utf-8")
    loaded = []
    merge = status_phrases._merge_phrase_file

    def recording(catalog, path, **kwargs):
        loaded.append(path)
        return merge(catalog, path, **kwargs)
    monkeypatch.setattr(status_phrases, "_merge_phrase_file", recording)
    token = set_hermes_home_override(str(home))
    try:
        status_phrases.resolve_status_phrase_catalog({}, "discord")
    finally:
        reset_hermes_home_override(token)
    assert len(loaded) == 3, loaded                   # Hermes loads each file of the folder in the turn
    values = sum(_values(path.read_text(encoding="utf-8")) for path in loaded)
    if not api.home_unreadable(home):
        assert values <= 20_000, values


def _phrases_by_alias(length: int, count: int) -> str:
    return "s: &s " + "x" * length + "\nstatus: [[" + ", ".join(["*s"] * count) + "]]\n"


def _locale_by_alias(length: int, depth: int, leaves: int) -> str:
    text = "k: &k " + "a" * length + "\nm:\n"
    for level in range(depth):
        text += "  " * (level + 1) + "*k :\n"
    return text + "".join("  " * (depth + 1) + f"leaf{i}: x\n" for i in range(leaves))


@pytest.mark.parametrize("where", ["status phrases", "language overlay"])
def test_red_what_hermes_readers_build_from_yaml_the_look_passes_is_bounded(api, tmp_path, where):
    """Hermes' readers build text from the YAML they load in a member's turn: the status phrases ``str()`` each item,
    the language overlay makes a key for each leaf from the keys above it (``agent/i18n_layers.py:flatten``). An alias
    is one value there and its anchor's whole text (the independent review of 4.2.6, third round, executed at Hermes'
    readers on main: 12 000 aliases of an 82 KB text took the phrases 3.8 s and 959 MB). If the look passes such a
    file, what Hermes' reader allocates for it stays under 16 MiB. Red on 4.2.5: about 40 MB and 40 MB."""
    import tracemalloc

    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    home = tmp_path / "members"
    if where == "status phrases":
        from gateway.status_phrases import resolve_status_phrase_catalog

        path = home / "status_phrases.yaml"
        path.parent.mkdir(parents=True)
        path.write_text(_phrases_by_alias(20_000, 2_000), encoding="utf-8")

        def read():
            token = set_hermes_home_override(str(home))
            try:
                resolve_status_phrase_catalog({}, "discord")
            finally:
                reset_hermes_home_override(token)
    else:
        i18n = pytest.importorskip("agent.i18n_layers")
        path = home / "locales" / "en.yaml"
        path.parent.mkdir(parents=True)
        path.write_text(_locale_by_alias(2_000, 20, 1_000), encoding="utf-8")

        def read():
            i18n.parse_locale_file(path)
    if api.home_unreadable(home):
        return                               # refused by the look: Hermes is never asked to read it for a member
    tracemalloc.start()
    try:
        read()
        peak = tracemalloc.get_traced_memory()[1]
    finally:
        tracemalloc.stop()
    assert peak <= 16 << 20, peak


def _dotenv_chain(form: str) -> bytes:
    """A ``.env`` whose lines each name the line before ten times, written as ``form``."""
    head = "ANTHROPIC_API_KEY=" + "a" * 1000 + "\n"
    if form == "on one line each":
        body = "".join("ANTHROPIC_API_KEY=" + "${ANTHROPIC_API_KEY}" * 10 + "\n" for _ in range(6))
    elif form == "a quoted value over two lines":
        body = "".join('ANTHROPIC_API_KEY="\n' + "${ANTHROPIC_API_KEY}" * 10 + '"\n' for _ in range(6))
    elif form == "a NUL inside each reference":
        body = "".join("ANTHROPIC_API_KEY=" + "$\x00{ANTHROPIC_API_KEY}" * 10 + "\n" for _ in range(6))
    else:
        return (head + "".join("ANTHROPIC_API_KEY=" + "${ANTHROPIC_API_KEY}" * 10 + "\n" for _ in range(6))
                ).encode("utf-16")
    return (head + body).encode("utf-8")


@pytest.mark.parametrize("form", ["on one line each", "a quoted value over two lines", "a NUL inside each reference",
                                  "UTF-16"])
def test_red_a_dotenv_whose_values_grow_as_hermes_fills_them_in_is_named(api, tmp_path, form):
    """The independent review of 4.2.6, fourth and fifth rounds (executed on main): Hermes fills in ``${NAME}`` in each
    value of a profile's ``.env`` from the lines before it, also when the check asks it about the home; a chain of ten
    references a line grew 2.5 KB to 10^9 characters (the check 16 to 21 s and 1.2 GB, a turn at its 6 GB cap). Hermes
    reads the file with its own decoder and parser: a quoted value over two lines, a NUL dropped and UTF-16 hid the
    chain from a reading line by line. Hermes' own reading of the file grows that far, and the look names it in every
    form; a reference in a comment, which Hermes' parser drops, is none. Red on 4.2.5: no finding."""
    home = tmp_path / "members"
    home.mkdir()
    (home / ".env").write_bytes(_dotenv_chain(form))
    try:
        from hermes_cli.dotenv_parser import decode_dotenv_bytes, parse_dotenv_text
    except ImportError:
        pass
    else:
        values = dict(parse_dotenv_text(decode_dotenv_bytes((home / ".env").read_bytes())))
        assert values["ANTHROPIC_API_KEY"].count("${ANTHROPIC_API_KEY}") == 10     # as Hermes reads it
    assert [path.name for path, _what in api.home_unreadable(home)] == [".env"]
    (home / ".env").write_text("A=x # " + "${B}" * 9 + "\n", encoding="utf-8")
    assert api.home_unreadable(home) == []


# ── the class review of 4.2.6 ─────────────────────────────────────────────────────────────────────────────────

def _aliases_of_an_earlier_document(n: int) -> str:
    head = "a: &a {" + ", ".join(f"{i}: 0" for i in range(800)) + "}\nb: &b [" + ", ".join(["*a"] * 60) + "]\n"
    return head + "--- *b\n" * max(0, (n - len(head)) // 7)


def _anchors_of_each_document(n: int) -> str:
    doc = "a: &a {" + ", ".join(f"{i}: 0" for i in range(300)) + "}\nb: [" + ", ".join(["*a"] * 60) + "]\n---\n"
    return doc * max(1, n // len(doc))


def _a_mapping_merged_again_and_again(n: int) -> str:
    head = "a: &a {" + ", ".join(f"k{i}: {i}" for i in range(40)) + "}\nl:\n"
    return head + "- {<<: *a}\n" * max(0, (n - len(head)) // 11)


def _look_seconds(api, home, runs: int = 3) -> float:
    best = None
    for _ in range(runs):
        started = time.perf_counter()
        api.home_unreadable(home)
        took = time.perf_counter() - started
        best = took if best is None else min(best, took)
    return best


@pytest.mark.parametrize("form", ["aliases of an earlier document's anchor", "anchors of each document repeated",
                                  "a mapping merged again and again"])
def test_red_the_looks_own_time_with_hermes_parsers_grows_with_what_it_reads(api, tmp_path, form):
    """The class review of 4.2.6 (executed on main): the look replayed the keys of an anchor at each alias, also of an
    earlier document's anchor, and counted values only after the file; 127 KB at the top of a member's home took it
    515 s (4.2.5: 1.2 s), and every member's message waited. With Hermes' two parsers (ruamel's C one and its pure one),
    the look at 24 KiB of each form at the top of the home takes at most four times what it takes for a plain list of
    that size, and names the file. Red on 4.2.6 before the class review: the first form."""
    text = {"aliases of an earlier document's anchor": _aliases_of_an_earlier_document,
            "anchors of each document repeated": _anchors_of_each_document,
            "a mapping merged again and again": _a_mapping_merged_again_and_again}[form](24 * KIB)
    home, plain = tmp_path / "members", tmp_path / "plain"
    for folder, body in ((home, text), (plain, "x: [" + ", ".join(["p"] * (24 * KIB // 3)) + "]\n")):
        folder.mkdir()
        (folder / "x.yaml").write_text(body, encoding="utf-8")
    took, control = _look_seconds(api, home), _look_seconds(api, plain)
    assert took <= 4 * control + 0.05, (form, round(took, 3), round(control, 3))
    assert [path.name for path, _what in api.home_unreadable(home)] == ["x.yaml"]


_LONG = "x" * 4_000


@pytest.mark.parametrize("form,passes", [
    ({"progress.working_heartbeat": "{minutes:>1000000000} min {detail}"}, False),
    ({"progress.working_heartbeat": "{minutes:.65} min {detail}"}, False),
    ({"progress.working_heartbeat": "{detail:>{minutes}} min"}, False),
    ({"progress.working_heartbeat": "{minutes:>\u0661\u0660\u0660} min {detail}"}, False),
    ({"busy.ack_detail_wrap": "{detail}" * 13}, False),
    ({"busy.ack": _LONG + "{head}{detail}{tail}" + "y" * 200}, False),
    ({"progress.working_heartbeat": "{minutes:9} min {detail}"}, True),
    ({"progress.working_heartbeat": "{minutes:>64} min {detail}"}, True),
    # the busy notice's texts at the bounds, filled into each other as Hermes fills them (gateway/run_busy.py)
    ({"busy.running_tool": _LONG[:3_900] + "{tool}" * 12, "busy.ack_detail_wrap": _LONG[:3_900] + "{detail}" * 12,
      "busy.ack": _LONG[:3_900] + "{head}" + "{detail}" * 10 + "{tail}"}, True),
])
def test_red_hermes_formats_no_locale_text_the_look_passes_beyond_a_few_mb(api, tmp_path, monkeypatch, form, passes):
    """The class review of 4.2.6 (executed on main): Hermes fills in its language overlay with ``str.format``
    (``agent/i18n.py:t``) and catches no ``MemoryError``; ``{minutes:>1000000000}`` in ``locales/en.yaml`` made the
    progress notice of a long turn 1 GB; and Hermes fills one text into another (the busy notice: a tool's line, its
    wrap, the notice), so texts of 7 000 ``{detail}`` each made 24 characters 1.18 * 10^9 (its second look). The look
    refuses a width or precision above 64 or from another field, more than 12 fields and more than 4 096 characters a
    text, and passes Hermes' own kind of text; where it passes the overlay, Hermes' texts filled into each other as
    the busy notice fills them allocate at most 32 MiB. Red on 4.2.6 before the class review: the look passed every
    form."""
    import tracemalloc

    from agent import i18n
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    home = tmp_path / "members"
    (home / "locales").mkdir(parents=True)
    lines = {}
    for key, text in form.items():
        group, name = key.split(".")
        lines.setdefault(group, []).append(f"    {name}: \"{text}\"\n")
    (home / "locales" / "en.yaml").write_text(
        "gateway:\n" + "".join(f"  {group}:\n" + "".join(items) for group, items in lines.items()), encoding="utf-8")
    found = api.home_unreadable(home)
    assert (found == []) == passes, found
    if found:
        return                               # refused by the look: Hermes is never asked to read it for a member
    monkeypatch.setenv("HERMES_LANGUAGE", "en")
    token = set_hermes_home_override(str(home))
    try:
        i18n.reset_language_cache()
        i18n.t("gateway.busy.ack")                                      # the catalogs loaded, nothing formatted yet
        tracemalloc.start()
        try:
            beat = i18n.t("gateway.progress.working_heartbeat", minutes=5, detail="x")
            tool = i18n.t("gateway.busy.running_tool", tool="web_search")
            detail = i18n.t("gateway.busy.ack_detail_wrap", detail=", ".join([tool] * 3))
            notice = i18n.t("gateway.busy.ack", head=i18n.t("gateway.busy.queued_head"), detail=detail,
                            tail=i18n.t("gateway.busy.queued_tail"))
            peak = tracemalloc.get_traced_memory()[1]
        finally:
            tracemalloc.stop()
    finally:
        reset_hermes_home_override(token)
        i18n.reset_language_cache()
    assert peak <= 32 << 20, (peak, len(beat), len(notice))


@pytest.mark.parametrize("names", ["distinct", "ten, again and again"])
@pytest.mark.parametrize("value", ["", "x"])
def test_red_the_dotenv_the_look_passes_costs_hermes_resolver_little(api, tmp_path, value, names):
    """The class review of 4.2.6 (executed on main): Hermes fills in each line of a ``.env`` that carries a value from
    a copy of the environment and of every name before it, in time that grows with the lines times the names; 19 349
    names with empty values (128 KiB) passed the look and took the check 138 s, and its second look passed 1 024 names
    over 177 249 lines (6.4 s a reading). The largest ``.env`` the look passes, of distinct names or of ten names set
    again and again, costs Hermes' reading of the home's dotenv layers at most 0.1 s (the shortest of three; 14 ms
    measured on two cores at 1 024 names), and one line more is named. Red on 4.2.6 before the class review: the look
    passed 128 KiB of names."""
    resolve = pytest.importorskip("hermes_cli.env_loader").resolve_home_dotenv
    home = tmp_path / "members"
    home.mkdir()
    bound = getattr(api, "HOME_ENV_NAMES", None)
    count = bound if bound is not None else (128 * KIB) // len(f"A{0:x}={value}\n")
    width = 10 if names != "distinct" else count
    lines = "".join(f"A{i % width:x}={value}\n" for i in range(count))
    while len(lines.encode()) > api.SMALL_FILE_LIMIT:
        lines = lines[: len(lines) // 2]
    (home / ".env").write_text(lines, encoding="utf-8")
    if api.home_unreadable(home):
        pytest.fail("the look refuses the largest .env it is to pass")
    best = None
    for _ in range(3):
        started = time.perf_counter()
        resolve(home)
        took = time.perf_counter() - started
        best = took if best is None else min(best, took)
    assert best <= 0.1, (count, round(best, 3))
    (home / ".env").write_text(lines + f"B={value}\n", encoding="utf-8")
    assert api.home_unreadable(home), "one line more passes"


# Every character Python's str.splitlines ends a line at, and CR LF.
_LINE_ENDS = {"LF": "\n", "CR": "\r", "CRLF": "\r\n", "VT": "\x0b", "FF": "\x0c", "FS": "\x1c", "GS": "\x1d",
              "RS": "\x1e", "NEL": "\x85", "LS": "\u2028", "PS": "\u2029"}


@pytest.mark.parametrize("encoding", ["utf-8", "utf-16"])
@pytest.mark.parametrize("end", list(_LINE_ENDS))
def test_red_a_dotenv_of_more_lines_than_the_look_lets_hermes_parse_is_named_whatever_ends_them(api, tmp_path, end,
                                                                                                 encoding):
    """The second review of 4.2.6 (NB2, executed on main, 1.0.6 and 0.23.2): Hermes' parser ends a ``.env`` line at CR
    too, and 500 000 bare names in a mebibyte of CR lines passed the look (it counted LF bytes) and took the check
    158.6 s. For each character that can end a line, a ``.env`` of one more bare name than ``HOME_ENV_LINES``, each
    ended by it: where Hermes' own reading (its decoder and its parser) takes more lines than that, the look names the
    file. Red before: the CR forms passed."""
    home = tmp_path / "members"
    home.mkdir()
    path = home / ".env"
    path.write_bytes((("A" + _LINE_ENDS[end]) * (api.HOME_ENV_LINES + 1)).encode(encoding))
    try:
        from hermes_cli.dotenv_parser import parse_dotenv_file
    except ImportError:                              # 0.23.2
        from hermes_cli.env_loader import _parse_dotenv_file as parse_dotenv_file
    bindings = len(parse_dotenv_file(path))
    if bindings <= api.HOME_ENV_LINES:
        assert bindings <= 1, (end, bindings)        # no line end for Hermes: one statement, or none
        return
    assert api._dotenv_grows(home) == [(path, api.ENV_NAMES)], (end, bindings)
