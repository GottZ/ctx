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


def _seconds(load, text: str) -> float:
    """The shortest of three loads of ``text``, one where it took a second or more (a load that raises counts as well:
    Hermes' load fails then, after that time)."""
    best = None
    for _ in range(3):
        started = time.perf_counter()
        try:
            load(text)
        except Exception:  # noqa: BLE001 -- the cost of a load that fails is a cost too
            pass
        took = time.perf_counter() - started
        best = took if best is None else min(best, took)
        if best >= 1.0:
            break
    return best


def _loaders():
    import hermes_yaml
    from ruamel.yaml import YAML

    def pure(text):
        parser = YAML(typ="safe", pure=True)
        parser.version = (1, 1)
        return parser.load(text)
    return {"hermes": hermes_yaml.safe_load, "pure": pure}


# Two sizes 16 times apart, the larger within what the look lets Hermes load in a turn (HOME_TURN_BYTES, 128 KiB): a
# load whose time is linear in the size takes about 16 times as long at the larger one, one that is quadratic about 256
# times. The bound sits between (16 ** 1.4), far enough from both for a loaded runner.
SMALL, LARGE = 7 * KIB + 512, 120 * KIB
GROWTH = 48


def test_red_no_yaml_document_the_look_passes_costs_hermes_loader_more_than_its_size(api, tmp_path):
    """Each form of the family at 7.5 KiB and at 120 KiB, placed where Hermes reads it in every routed turn
    (``status_phrases.yaml``): where the look passes both, the time of each loader (Hermes' ``safe_load``, ruamel's pure
    parser alone) at the larger size stays within 48 times its time at the smaller one (linear: 16 times). A form whose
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
            before, after = _seconds(load, small[form]), _seconds(load, large[form])
            if after > GROWTH * max(before, 0.002):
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
