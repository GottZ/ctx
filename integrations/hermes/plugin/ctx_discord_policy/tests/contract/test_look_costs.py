"""What the look lets Hermes load costs Hermes, and the check, time that grows with its length (#738, point 2), measured with
Hermes' own readers: its loader (ruamel's C parser, the pure one where C stops), the view of a profile's file it makes for
a turn (references filled in), its writer, which an apply calls, and the plugin's findings over it.

The class of the issue is a scalar; what costs more than its length was searched for over scalars, keys and whole documents
(the classes are in ``tests/fakes/costly_yaml.py``, each with a document). Growth between two lengths is judged, not
speed (``tests/fakes/text_cost.py``).
"""

from __future__ import annotations

from contextlib import suppress

import pytest
from fakes import text_cost
from fakes.costly_yaml import COSTLY, ORDINARY, REFUSED

from contract.test_without_plugin import _forget_plugin_modules


@pytest.fixture
def api(hermes, tmp_path, monkeypatch):
    from dsp import hermes_api

    monkeypatch.setenv("HERMES_HOME", str(tmp_path))
    yield hermes_api
    _forget_plugin_modules()


def _loaded(text):
    from hermes_yaml import safe_load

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
        (home / "config.yaml").write_text(text, encoding="utf-8")
        with suppress(api.ConfigNotWritable):          # Hermes may refuse what it wrote, once it has written it
            api.config_as_written(home, api.read_config_raw(home))
    return write


# (form, which reader, the shorter of the two lengths): one for each cause that holds every supported Hermes (many tagged
# texts cost the writer of 1.0.6 and newer, not that of 0.23.2)
GAPS = [("base 60", "loaded", 16_000), ("base 60 with the tag that is none", "loaded", 16_000),
        ("base 60 in a block with its tag", "loaded", 16_000), ("keys of one hash", "loaded", 32_000),
        ("merge keys", "written", 1_200), ("folded lines", "written", 10_000), ("open references", "viewed", 500), ("a text an alias repeats", "viewed", 12_000)]
GAP = 2 * text_cost.FACTOR          # twice what a reader takes whose time grows with the length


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


@pytest.mark.parametrize("form", sorted(name for name, (_make, what) in COSTLY.items() if what not in ("TOO_MUCH_TEXT", "COMMENTS")))
def test_both_parsers_of_hermes_loader_show_the_look_a_costly_scalar(api, form):
    """The look reads the parsers' events: a tag in any spelling, a base-60 number in any style. (Comments are in none.)"""
    make, what = COSTLY[form]
    for name, parse in api._yaml_parsers():
        assert api._shape_of(parse(make(20_000))) == getattr(api, what), name
