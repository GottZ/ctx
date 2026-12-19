"""4.2.6 against Hermes' own YAML loader: what the look passes costs the loader no more than its size and its values
(#738 point 2, as a class).

The review of 4.2.5 found one YAML scalar within every bound of the look that cost Hermes' loader seconds: a YAML 1.1
sexagesimal integer of many parts in ``status_phrases.yaml`` (524 313 bytes: 3.8 to 8.5 s in every routed turn),
which ruamel computes part by part with a growing base. The class: which scalar forms cost the loader more than linear
time (by either parser it loads with), and what the YAML Hermes loads in every routed turn costs together. Both tests
here hold for each document of a family of forms what the look passes, against Hermes' ``hermes_yaml.safe_load`` (C
parser, the pure one where C raises) and ruamel's pure parser alone.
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
    }


def _values(text: str) -> int:
    """The nodes Hermes' loader builds for ``text`` (each mapping, list and scalar; an alias once), by ruamel's
    events: what its cost per value is counted on."""
    from ruamel.yaml import YAML

    parser = YAML(typ="safe", pure=True)
    parser.version = (1, 1)
    return sum(1 for event in parser.parse(text)
               if type(event).__name__ in ("ScalarEvent", "MappingStartEvent", "SequenceStartEvent"))


def _seconds(load, text: str) -> float:
    """The shorter of two loads of ``text`` (a load that raises counts as well: Hermes' load fails then)."""
    best = None
    for _ in range(2):
        started = time.perf_counter()
        try:
            load(text)
        except Exception:  # noqa: BLE001 -- the cost of a load that fails is a cost too
            pass
        took = time.perf_counter() - started
        best = took if best is None else min(best, took)
    return best


def _loaders():
    import hermes_yaml
    from ruamel.yaml import YAML

    def pure(text):
        parser = YAML(typ="safe", pure=True)
        parser.version = (1, 1)
        return parser.load(text)
    return {"hermes": hermes_yaml.safe_load, "pure": pure}


def test_red_no_yaml_document_the_look_passes_costs_hermes_loader_more_than_its_size_and_values(api, tmp_path):
    """Each loader's cost is measured here on documents whose cost is linear (one long word: per byte; flow lists of
    ints, booleans and words: per value), and every document of the family the look passes must stay within four times
    that (the bytes and values it holds, priced at the dearer rate) plus 50 ms. A form whose cost grows faster than its
    size stands out by far: on 4.2.5 the look passed 256 KiB of ``1:00:00…``, which cost Hermes' loader about 0.7 s
    against 0.003 s for its bytes. Red on 4.2.5: the sexagesimal integers, plain, tagged and quoted with a tag."""
    loaders = _loaders()
    rate = {}
    for name, load in loaders.items():
        word = "x: " + "a" * (256 * KIB) + "\n"
        per_byte = _seconds(load, word) / len(word)
        per_value = max(_seconds(load, text) / _values(text) for text in (
            "x: [" + "1, " * 20_000 + "1]\n", "x: [" + "yes, " * 15_000 + "no]\n", "x: [" + "ab, " * 20_000 + "a]\n"))
        rate[name] = (per_byte, per_value)
    over = []
    for size in (32 * KIB, 256 * KIB):
        for form, text in _forms(size).items():
            home = tmp_path / f"{form.replace(' ', '_').replace(',', '')}-{size}"
            home.mkdir()
            (home / "status_phrases.yaml").write_text(text, encoding="utf-8")
            if api.home_unreadable(home):
                continue                     # refused by the look: Hermes is never asked to load it for a member
            values = _values(text)
            for name, load in loaders.items():
                per_byte, per_value = rate[name]
                took = _seconds(load, text)
                allowed = 4 * (per_byte * len(text) + per_value * values) + 0.05
                if took > allowed:
                    over.append((form, size, name, round(took, 3), round(allowed, 3)))
    assert not over, over


def test_red_the_yaml_hermes_loads_in_a_members_turn_is_bounded_in_values_together(api, tmp_path, monkeypatch):
    """Hermes loads every status phrase file of a member's home in every routed turn
    (``gateway/status_phrases.py:resolve_status_phrase_catalog``), each with its loader, at a cost per value: three
    files of 9 000 values each, each within the bound of one document, cost a turn three times one. If the look passes
    such a home, the YAML Hermes loaded for the turn holds at most 20 000 values (with ``config.yaml``). Red on 4.2.5:
    the look passed 27 000 values in three files."""
    from gateway import status_phrases
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    home = tmp_path / "members"
    (home / "status_phrases").mkdir(parents=True)
    for number in range(3):
        (home / "status_phrases" / f"p{number}.yaml").write_text(
            "thinking: [" + ", ".join(f"p{i}" for i in range(8_998)) + "]\n", encoding="utf-8")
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
