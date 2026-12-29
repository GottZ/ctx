"""What the look lets Hermes load costs Hermes, and the check, time that grows with its length (#738, point 2), measured with
Hermes' own readers: its loader (ruamel's C parser, the pure one where C stops), the view of a profile's file it makes for
a turn (references filled in), its writer, which an apply calls, and the plugin's findings over it.

The class of the issue is a scalar; what costs more than its length was searched for over scalars, keys and whole documents
(the classes are in ``tests/fakes/costly_yaml.py``, each with a document). Growth between two lengths is judged, not
speed (``tests/fakes/text_cost.py``).
"""

from __future__ import annotations

import tracemalloc
import warnings
from contextlib import suppress

import pytest
from fakes import text_cost
from fakes.costly_yaml import COSTLY, ENV, ENV_SPELLED, ORDINARY, REFUSED
from fakes.yaml_forms import FORMS

from contract.test_without_plugin import _forget_plugin_modules

pytestmark = pytest.mark.filterwarnings("ignore")      # what Hermes' loader says of a document made for it to say it


@pytest.fixture
def api(hermes, tmp_path, monkeypatch):
    from dsp import hermes_api

    monkeypatch.setenv("HERMES_HOME", str(tmp_path))
    yield hermes_api
    _forget_plugin_modules()


def _anew():
    """Nothing is kept of the documents read so far. What a document costs is what its first reading costs, and ``growth``
    reads each more than once."""
    import hermes_yaml

    getattr(hermes_yaml, "_PARSED", {}).clear()


def _loaded(text):
    from hermes_yaml import safe_load

    _anew()
    return safe_load(text)


def _viewed(api):
    from dsp.managed import allowed

    def view(text):
        """What the check makes of a loaded document, beside loading it."""
        config = api.to_plain(_loaded(text), distinct=False)
        api.effective_config(config)
        allowed.findings(config)
    return view


def _written(api, home):
    """What an apply has Hermes write, on a copy of the file."""
    def write(text):
        _anew()
        (home / "config.yaml").write_text(text, encoding="utf-8")
        with suppress(api.ConfigNotWritable):          # Hermes may refuse what it wrote, once it has written it
            api.config_as_written(home, api.read_config_raw(home))
    return write


@pytest.mark.parametrize("reader", ["loaded", "viewed", "written"])
def test_every_reading_that_is_measured_parses_its_document(api, tmp_path, monkeypatch, reader):
    """The second time as the first. Every cost in this file would be small, and every bound held, by a reader that remembers
    the document: if this is red, :func:`_anew` has more to forget."""
    from ruamel.yaml import YAML

    read = {"loaded": _loaded, "viewed": _viewed(api), "written": _written(api, tmp_path)}[reader]
    parses, load = [], YAML.load
    monkeypatch.setattr(YAML, "load", lambda yaml, stream: parses.append(yaml) or load(yaml, stream))
    read("note: imports and caches\n")
    counts = []
    for text in ("note: a text\n", "note: a text\n", "note: another\n"):
        parses.clear()
        read(text)
        counts.append(len(parses))
    assert counts[0] > 0 and counts == counts[:1] * 3, counts


# (form, which reader, the shorter of the two lengths): one for each cause of time that holds every supported Hermes (many
# tagged texts cost the writer of 1.0.6 and newer, not that of 0.23.2; an anchored list that of 1.0.8 and newer:
# :func:`test_red_an_anchored_list_costs_hermes_writer_the_square_of_its_length`)
GAPS = [("tag lines", "loaded", 24_000), ("base 60", "loaded", 16_000), ("base 60 with the tag that is none", "loaded", 16_000),
        ("base 60 in a block with its tag", "loaded", 16_000), ("keys of one hash", "loaded", 32_000),
        ("merge keys", "written", 1_200), ("folded lines", "written", 10_000), ("open references", "viewed", 500),
        ("a text an alias repeats", "viewed", 16_000)]
# Twice what a reader takes whose time grows with the length: a gap is shown, not told from a linear reader on a busy host
# (one can measure as much there). That the look's readers are linear is held to ``text_cost.LINE``.
GAP = 2 * text_cost.FACTOR


@pytest.mark.parametrize("form, reader, length", GAPS, ids=[gap[0] for gap in GAPS])
def test_red_a_costly_document_costs_hermes_more_than_its_length_and_the_look_names_it(api, hermes, tmp_path, form, reader,
                                                                                     length):
    """Each cause of ``COSTLY`` against the reader it holds: the work grows faster than the document (the gap), and the
    look names the document before Hermes gets it. Red on 4.2.8: the look passes it."""
    make, what = COSTLY[form]
    read = {"loaded": _loaded, "viewed": _viewed(api), "written": _written(api, tmp_path)}[reader]
    grew = 0.0
    for _ in range(3):                                 # ``growth`` keeps the least it measures: a busy host hides a gap
        grew = max(grew, text_cost.growth(read, make, length=length))
        if grew > GAP:
            break
    hermes.write_report(f"yaml-cost-{form.replace(' ', '-')}", {"length": length, "factor": text_cost.FACTOR, "grew": grew})
    assert grew > GAP, f"{form} grew {grew:.0f} times over {text_cost.FACTOR} times the length: no gap here"
    named = api._yaml_shape(make(length * text_cost.FACTOR))
    assert named is not None
    assert named == getattr(api, what)


def test_red_an_anchored_list_costs_hermes_writer_the_square_of_its_length(api, hermes, tmp_path):
    """Hermes' writer copies each anchored block before it merges it, and ruamel's copy of a list copies the marks of all its
    entries once for each: 12 KB took 26 s, with the configuration lock held in an apply. Compared with the same
    list without the anchor. Not before 1.0.8, whose writer is the first to copy. Red on 4.2.8: the look passes it."""
    make, what = COSTLY["an anchored list"]
    if "deepcopy(current)" in (hermes.src / "utils" / "files.py").read_text(encoding="utf-8"):
        write, document = _written(api, tmp_path), make(2_400)
        write(document.replace("&n ", ""))         # imports and caches
        plain = min(text_cost._seconds(write, document.replace("&n ", "")) for _ in range(3))
        assert text_cost._seconds(write, document) > 6 * plain
    assert api._yaml_shape(make(2_400)) == getattr(api, what)


@pytest.mark.parametrize("form", ["one anchor name again and again", "numbers with an exponent and no dot"])
def test_red_what_hermes_loader_warns_about_it_warns_about_once_for_each(api, form):
    """A warning of several lines with a piece of the file for each value, in the log and kept in memory: 25 to 34 MB for
    256 KB. Red on 4.2.8: the look passes it."""
    make, what = COSTLY[form]
    counts = []
    for length in (400, 4_000):
        with warnings.catch_warnings(record=True) as said:
            warnings.simplefilter("always")
            _loaded(make(length))
        counts.append((len(said), sum(len(str(w.message)) for w in said)))
    assert counts[1][0] >= 9 * counts[0][0] and counts[1][1] > 20 * 4_000, counts
    assert api._yaml_shape(make(4_000)) == getattr(api, what)


def test_red_a_prefix_is_written_out_in_hermes_memory_at_each_tag(api):
    """What a ``%TAG`` line stands for is in the text once and in the loader's memory with every node tagged with it. Red on
    4.2.8: the look passes it."""
    peaks = []
    for length in (4_000, 32_000):
        document = "%TAG !p! " + "x" * (length // 2) + "\n---\nnote: [a" + ", !p!x []" * (length // 18) + "]\n"
        tracemalloc.start()
        with suppress(Exception):                  # no such tag: refused once all of it is in memory
            _loaded(document)
        peaks.append(tracemalloc.get_traced_memory()[1])
        tracemalloc.stop()
    assert peaks[1] > 24 * peaks[0], peaks         # eight times the length
    assert api._yaml_shape("%TAG !p! " + "x" * 64_000 + "\n---\nnote: [a" + ", !p!x []" * 7_000 + "]\n") == api.TOO_MUCH_TEXT


@pytest.mark.parametrize("form", sorted(ENV))
def test_the_look_counts_an_env_value_no_shorter_than_hermes_makes_it(api, tmp_path, monkeypatch, form):
    """What ``${...}`` in a ``.env`` comes to is counted, not built: against Hermes' own reader of the file, over the files the
    look passes and a few people write. Hermes fills a value in from the lines before it, so each line can double it (the
    gap: 21 short lines are 100 MB)."""
    from hermes_cli.env_loader import resolve_home_dotenv

    def filled_in():
        return max((len(value) for value in resolve_home_dotenv(tmp_path, lookup_env={"PATH": "p" * 300}).values()), default=0)
    monkeypatch.setenv("PATH", "p" * 300)
    path = tmp_path / ".env"
    make, passes, _fails, _what = ENV[form]
    ordinary = ("HOST=example.org\nexport BASE=https://${HOST}/v1\nOPENAI_BASE_URL=\"${BASE}\"\nX='${BASE}'\nY=${NOPE:-none}\n"
                "K='a\n${BASE}\nB=${BASE}'\nZ=${K}${K}\nA=1\nA=${A}${A}\nP=${PATH}${PATH}\n")
    for text in (make(passes), ordinary):
        path.write_text(text, encoding="utf-8")
        _path, what, longest = api._env_shape(tmp_path)
        assert what is None and longest >= filled_in(), (text[:80], longest, filled_in())
    if form == "each names the one before it twice":
        path.write_text(make(12), encoding="utf-8")
        before = filled_in()
        path.write_text(make(15), encoding="utf-8")
        assert filled_in() > 7 * before


@pytest.mark.parametrize("form", sorted(ENV_SPELLED))
def test_the_look_sees_an_env_file_grow_however_it_is_spelled(api, tmp_path, form):
    """A parser of the plugin's own took a quote, a line end or an escape for something else than Hermes does, and counted a
    file that doubles with each line as one that does not (the second reading of this version). Hermes' parser is asked.
    Where this Hermes reads the spelling as growth, the look names it; where it does not, nothing grows."""
    from hermes_cli.env_loader import resolve_home_dotenv

    (tmp_path / ".env").write_bytes(ENV_SPELLED[form](8))
    longest = max((len(value) for value in resolve_home_dotenv(tmp_path, lookup_env={}).values()), default=0)
    assert api._env_shape(tmp_path)[1] is None and api._env_shape(tmp_path)[2] >= longest
    (tmp_path / ".env").write_bytes(ENV_SPELLED[form](25))
    if longest > 500:
        assert api._env_shape(tmp_path)[1] == api.ENV_TEXT
        assert api.home_unreadable(tmp_path) == [(tmp_path / ".env", api.ENV_TEXT)]


@pytest.mark.parametrize("form", ["a row of spaces", "references nothing closes"])
def test_red_an_env_value_costs_hermes_parser_the_square_of_its_length(api, tmp_path, form):
    """python-dotenv's patterns for a comment after a value and for a reference (the second reading of this version: 16 KB of
    either kept the check more than 10 s). The look names it before Hermes' parser is asked."""
    from hermes_cli.env_loader import resolve_home_dotenv

    make, _passes, _fails, what = ENV[form]

    def read(text):
        (tmp_path / ".env").write_text(text, encoding="utf-8")
        resolve_home_dotenv(tmp_path, lookup_env={})
    assert text_cost.growth(read, make, length=700) > GAP
    (tmp_path / ".env").write_text(make(700 * text_cost.FACTOR), encoding="utf-8")
    assert api._env_shape(tmp_path)[1] == getattr(api, what)


PIECES_ENV = (" ", "\t", "\u00a0", "\x0c", "'", '"', "`", "\\", "\\'", '\\"', "=", "#", " #", "$", "${", "${A}", "${A:-", "}", "A", "export ",
              "'\n", '"\n', "\\\n", "A=\n", "A='\n", "\r", "#\n")


@pytest.mark.parametrize("piece", PIECES_ENV, ids=ascii)
def test_an_env_file_the_look_passes_costs_hermes_time_that_grows_with_its_length(api, tmp_path, piece):
    """One piece again and again, by itself and in a value written each way, through Hermes' parser with the references filled
    in and the secret scope's reader."""
    from agent.secret_scope import load_env_file
    from hermes_cli.env_loader import resolve_home_dotenv

    def read(text):
        (tmp_path / ".env").write_bytes(text.encode())
        with suppress(Exception):
            resolve_home_dotenv(tmp_path, lookup_env={})
        with suppress(Exception):
            load_env_file(tmp_path / ".env")
    for before, after in (("", "\n"), ("A=", "\n"), ("A=x", "y\n"), ("A='", "'\n"), ('A="', '"\n'), ("'", "'=x\n")):
        def document(length, before=before, after=after):
            return before + (piece * (length // len(piece) + 1))[:length] + after
        (tmp_path / ".env").write_bytes(document(1_500 * text_cost.FACTOR).encode())
        if api._env_shape(tmp_path)[1] is None:
            assert not text_cost.keeps_growing(read, document, length=1_500), (before, after)


@pytest.mark.parametrize("form", sorted(FORMS))
def test_no_form_the_look_passes_costs_hermes_more_than_its_length(api, tmp_path, form):
    """The search of the unit suite, asked of Hermes' own readers: over what YAML's grammar allows, a form the look does not
    name costs none of them more than its length. Its C parser is asked where something stands outside of the document's
    values, its writer about blocks and what is written at a node; each over lengths by how fast it is, since a cost that
    grows with the square shows sooner in Python than in C."""
    make, group = FORMS[form], form.split(":")[0]
    if api._yaml_shape(make(12_000)) is not None:
        return

    def tolerant(work):
        def run(text):
            with suppress(Exception):
                work(text)
        return run
    parse = api._yaml_parsers()[0][1]
    outside, blocks = group in ("before", "one long, many small"), group in ("nodes", "one block") or group.startswith("blocks")
    for name, work, length, asked in (("C parser", lambda text: sum(1 for _event in parse(text)), 16_000, outside),
                                      ("loader", _loaded, 3_000, True),
                                      ("writer", _written(api, tmp_path), 400, outside or blocks)):
        if asked and text_cost.keeps_growing(tolerant(work), make, length=length):
            assert api._yaml_shape(make(length * text_cost.FACTOR)) is not None, name      # named by then: a bound is a number


# What Hermes' readers of a configuration look for in its texts: references, credentials, YAML's own signs
PIECES = ("${", "${A", "${A}", "$", "%", "{", "}", "a=", "://", "@", "*", "&", "!", "|", "'", "\"", "\\", "\n", "0:", "1_",
          "sk-", "Bearer ", "<<: ")


@pytest.mark.parametrize("piece", PIECES, ids=ascii)
def test_a_text_the_look_passes_costs_hermes_time_that_grows_with_its_length(api, piece):
    """A text made of one piece, as a value and as a key, quoted: whatever the look passes. Red on 4.2.8: ``${``."""
    import json

    view = _viewed(api)
    for form in ("note: {}\n", "note:\n  ? {}\n  : a\n"):
        def document(length, form=form):
            return form.format(json.dumps((piece * (length // len(piece) + 1))[:length], ensure_ascii=False))
        if api._yaml_shape(document(text_cost.SHORT * text_cost.FACTOR)) is None:
            assert text_cost.growth(view, document) <= text_cost.LINE, form


@pytest.mark.parametrize("form", sorted(ORDINARY))
def test_an_ordinary_document_is_read_by_hermes_and_passed_by_the_look(api, form):
    if "documents" not in form:                    # Hermes' readers take one document of a file
        assert isinstance(_loaded(ORDINARY[form]), dict)
    assert api._yaml_shape(ORDINARY[form]) is None


@pytest.mark.parametrize("form", sorted(REFUSED))
def test_what_hermes_loader_refuses_costs_nothing_and_is_passed(api, form):
    with pytest.raises(Exception):
        _loaded(REFUSED[form])
    assert api._yaml_shape(REFUSED[form]) is None


@pytest.mark.parametrize("form", sorted(name for name, (_make, what) in COSTLY.items()
                                        if what not in ("TOO_MUCH_TEXT", "COMMENTS", "DIRECTIVES")))
def test_both_parsers_of_hermes_loader_show_the_look_a_costly_scalar(api, form):
    """The look reads the parsers' events: a tag in any spelling, a base-60 number in any style, and where a block starts and
    ends, for the comments in it. (Rows of comments, and directives, are in none.)"""
    make, what = COSTLY[form]
    for name, parse in api._yaml_parsers():
        assert api._shape_of(parse(make(20_000)), text=make(20_000)) == getattr(api, what), name
