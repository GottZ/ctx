"""What the look at a member profile's home lets Hermes load costs time that grows with its length and not faster (#738,
point 2).

The check reads a profile's ``config.yaml`` about forty times (Hermes' left-core reading, its resolver, its view of the
file, the plugin's own copy) and runs in the gateway, for a member's message, at most every ten seconds; a scalar that
costs the square of its length costs that each time. The class, by what costs it: a number written long (base 60 among
them), keys that share a hash, a text Hermes' reference pattern tries again and again, text an alias or a tag's prefix
repeats, a block Hermes' writer copies for its anchor; and what no event of a parser shows: comments and directives, which
are read before the first one, and what a loader says about single values. Without Hermes here: PyYAML's two parsers and its loader stand in for ruamel's, which build the same values; the contract suite
measures Hermes' own readers over the same documents.
"""

from __future__ import annotations

import time
from contextlib import suppress

import pytest
from fakes import text_cost
from fakes.costly_yaml import COSTLY, ORDINARY, REFUSED
from fakes.yaml_forms import FORMS
from unit.test_manage import world  # noqa: F401  (fixture)
from unit.test_reader_parity import _place

from dsp import hermes_api, manage
from dsp.managed import restricted, withdraw

WHERE = ["config.yaml", "manifest", "SKILL.md", "status_phrases.yaml", "backups/config/config.yaml.good.20261219-101742"]


def _put(home, where, text):
    if where in ("config.yaml", "manifest", "SKILL.md"):
        return _place(home, where, text)
    path = home / where
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    return path


@pytest.mark.parametrize("where", WHERE)
@pytest.mark.parametrize("form", sorted(COSTLY))
def test_a_costly_document_is_named_wherever_hermes_reads_yaml_of_the_home(tmp_path, form, where):
    """Red on 4.2.8: no finding, in none of the places."""
    make, what = COSTLY[form]
    path = _put(tmp_path / "members", where, make(20_000))
    found = hermes_api.home_unreadable(tmp_path / "members")
    if where == "SKILL.md" and "\n---\n" in make(20_000) and what != "DIRECTIVES":
        assert found == []                 # the document's own marker ends the frontmatter: Hermes parses what is before it
        return
    assert [where_ for where_, _what in found] == [path]
    assert found == [(path, getattr(hermes_api, what))]


@pytest.mark.parametrize("form", sorted({**ORDINARY, **REFUSED}))
def test_an_ordinary_document_is_none(tmp_path, form):
    """What real files hold, and each bound itself; and a skill's template (``{{ topic }}``), which Hermes' loader does not
    load and its reader of skills takes as text."""
    for where in WHERE:
        home = tmp_path / where.replace("/", "-")
        _put(home, where, {**ORDINARY, **REFUSED}[form])
        assert hermes_api.home_unreadable(home) == [], where


@pytest.mark.parametrize("form", sorted(COSTLY))
def test_the_finding_names_the_file_the_reason_and_the_remedy(world, form):
    home = world.home("members")
    make, what = COSTLY[form]
    path = home / "config.yaml"
    path.write_text(world.text("members") + make(20_000), encoding="utf-8")
    for prepared in (False, True):
        problems = manage.check_member_profile("members", world.root, prepared=prepared).problems
        assert len(problems) == 1 and problems[0].startswith(f"{path} holds "), problems
        assert "so the profile cannot be checked; " in problems[0], problems
        assert "far longer than its length says" in problems[0], problems
    lost = withdraw.lost_second_line("members", world.root)
    assert lost is not None and "beyond what the check reads (" in lost, lost
    assert hermes_api.bound_text(getattr(hermes_api, what)) != getattr(hermes_api, what)          # said in words


def test_the_copy_hermes_keeps_is_to_be_removed_not_edited(tmp_path):
    make, _what = COSTLY["base 60"]
    _put(tmp_path / "members", WHERE[-1], make(20_000))
    text, = restricted.home_blocked(tmp_path / "members")
    assert text.endswith("remove it (a copy Hermes keeps of config.yaml)"), text


def test_a_finding_shows_a_path_shortened_and_no_entry_is_offered_for_it():
    """Each finding below a long key held the key again and again: a file of 240 KB took the check 4.9 GB (the independent
    check of this version; the same on 4.2.8)."""
    from dsp.managed import allowed

    key = "k" * 100_000
    found = [f for f in allowed.findings({key: {f"s{i}": i for i in range(200)}, "n": {"m" * 80: {"o" * 80: {"p" * 80: 1}}}})
             if f.kind == allowed.UNCLASSIFIED]
    assert len(found) == 201 and len({f.keys for f in found}) == 201
    assert max(len(f.text) for f in found) < 2_000 and not any(f.unlockable for f in found), found[0].text
    assert not [f for f in allowed.findings({key: {"s1": 1}}, unlocked=[f"{key}.s1"]) if f.kind == allowed.UNCLASSIFIED]
    assert allowed.dotted((key, "s1")).startswith("kkkk") and allowed.dotted((key, "s1")).endswith("....s1")
    assert allowed.dotted(("agent", "personalities", "p" * 80)) == "agent.personalities." + "p" * 80
    deep = allowed.dotted(["top"] + ["m" * 80] * 98 + ["last"])
    assert len(deep) < 300 and deep.startswith("top.mmm") and " ... " in deep and deep.endswith("mmm.last")


def test_the_line_that_stands_in_for_a_file_is_yaml_whatever_its_texts_hold():
    """What JSON leaves as it is and YAML takes for a line end or refuses is escaped; the rest stays, one beyond U+FFFF too
    (JSON writes it as two, which YAML does not take)."""
    texts = {"k": "a\x7fb \x85 \u2028\u2029 \x9f \uffff \U0001f600 \u00e9 \ufeff \t\n\x1b 'on' \\u0041"}
    line = hermes_api._in_one_line(texts)
    assert line.count(b"\n") == 1 and line.endswith(b"\n")
    for name, parse in hermes_api._yaml_parsers():
        values = [event.value for event in parse(line.decode("utf-8")) if type(event).__name__ == "ScalarEvent"]
        assert values == ["k", texts["k"]], name


def test_the_default_profiles_file_is_read_as_before(tmp_path):
    """The bounds are for member profiles: the bot's own file, which names its operators, reads whatever it holds, and a
    small file of a member profile the hooks read does not."""
    make, _what = COSTLY["base 60"]
    path = tmp_path / "config.yaml"
    path.write_text("operators: ['1']\n" + make(200), encoding="utf-8")
    for _again in range(2):                                    # and neither answer is taken for the other's
        assert (hermes_api.read_yaml_cached(path, distinct=False) or {}).get("operators") == ["1"]
        assert hermes_api.read_yaml_cached(path, limit=hermes_api.SMALL_FILE_LIMIT, distinct=False) is None


def test_the_look_itself_costs_time_that_grows_with_the_document():
    """What it finds it finds in one pass, and what it passes too."""
    def seconds(text):
        best = float("inf")
        for _ in range(3):
            start = time.thread_time()
            hermes_api._yaml_shape(text)
            best = min(best, time.thread_time() - start)
        return best
    documents = {**{form: make for form, (make, _what) in COSTLY.items()},
                 "nearly a number": lambda n: "note: 1" + ":00" * (n // 3) + "x\n",
                 "nearly a float": lambda n: "note: 1" + "_1" * (n // 2) + ".1e\n",
                 "a list with an anchor and comments": lambda n: "a: &a\n" + "  - x # y\n" * 200 + "b: " + "x # " * (n // 4) + "\n",
                 "many short numbers": lambda n: "note: [" + "1:20, " * (n // 6) + "1]\n"}
    for form, make in documents.items():
        assert seconds(make(160_000)) < 64 * max(seconds(make(10_000)), 1e-3), form
    aliases = "a: &a {" + ", ".join(f"k{i}: x" for i in range(50)) + "}\nb: [" + ", ".join(["*a"] * 900) + "]\n"
    assert hermes_api._yaml_shape(aliases) is None and seconds(aliases) < 0.5


@pytest.mark.parametrize("form", sorted(FORMS))
def test_no_form_the_look_passes_costs_it_or_a_loader_more_than_its_length(form):
    """The search for the next one: over what YAML's grammar allows (``fakes/yaml_forms.py``), the look names a form, or its
    own work and a loader's grow no faster than the document. The C parser is fast, so a cost that grows with the square
    shows only over long documents (tag lines: 0.02 s at 16 KB, 1.7 s at 256 KB): it is measured there, the rest shorter.
    The contract suite asks Hermes' own loader and writer. Red on 4.2.8: ``%TAG lines``."""
    make = FORMS[form]
    assert not text_cost.keeps_growing(hermes_api._yaml_shape, make, length=2_000)
    if hermes_api._yaml_shape(make(2_000 * text_cost.FACTOR)) is None:
        for name, parse in hermes_api._yaml_parsers():
            def read(text, parse=parse):
                with suppress(Exception):
                    for _event in parse(text):
                        pass
            if name == "C" and text_cost.keeps_growing(read, make, length=16_000):
                assert hermes_api._yaml_shape(make(16_000 * text_cost.FACTOR)) is not None       # named by then


def test_what_the_look_counts_of_a_tag_is_what_the_parser_writes_out():
    """A ``%TAG`` prefix stands in the text once and in each node's tag again: 256 KB made 3.5 GB in Hermes' loader."""
    head = "%TAG !p! " + "x" * 50_000 + "\n---\n"
    most = hermes_api.HOME_TEXT // 50_001
    for node, name in (("[]", "list"), ("{}", "map"), ("{x: []}", "map of a list")):
        assert hermes_api._yaml_shape(head + "note: [a" + f", !p!x {node}" * (most - 1) + "]\n") is None, name
        assert hermes_api._yaml_shape(head + "note: [a" + f", !p!x {node}" * (most + 1) + "]\n") == hermes_api.TOO_MUCH_TEXT, name


def test_what_the_files_of_a_home_come_to_is_counted_together(tmp_path):
    """Each file within the bounds and a turn's work many times one of them (the reading of this version: 320 files of status
    phrases, 740 KB with aliases written out in each, 17 s in every turn). Red before: no finding."""
    folder = tmp_path / "members" / "status_phrases"
    folder.mkdir(parents=True)
    for form, what in (("x: &x '" + "x" * 500 + "'\ny: &y [" + ", ".join(["*x"] * 50) + "]\nz: [" + ", ".join(["*y"] * 80) + "]\n",
                        "TOO_MUCH_TEXT"),
                       ("y: &y [" + ", ".join(["x"] * 100) + "]\nz: [" + ", ".join(["*y"] * 300) + "]\n", "TOO_MANY_VALUES"),
                       ("z: [" + ", ".join(["1e5"] * 30) + "]\n", "WARNED")):
        for path in folder.iterdir():
            path.unlink()
        found = []
        for number in range(5):
            (folder / f"p{number}.yaml").write_text(form, encoding="utf-8")
            found.append(hermes_api.home_unreadable(tmp_path / "members"))
        assert found[0] == found[1] == [] and found[-1][0][1] == getattr(hermes_api, what), (what, found)


ENV = {
    "names": (lambda n: "".join(f"K{i}=v\n" for i in range(n)), 1_000, 1_001, "ENV_NAMES"),
    "each names the one before it twice": (lambda n: "A0=" + "x" * 50 + "\n" + "".join(
        f"export A{i} = \"${{A{i - 1}}} ${{A{i - 1}:-y}}\"\n" for i in range(1, n)), 15, 30, "ENV_TEXT"),
    "one name in itself": (lambda n: "A=" + "x" * 50 + "\n" + "A=${A}${A}\n" * n, 14, 30, "ENV_TEXT"),
    "over several lines": (lambda n: "A=" + "x" * 1_000 + "\nB='\n" + "${A}\n" * n + "'\nC=" + "${B}" * n + "\n", 40, 100, "ENV_TEXT"),
    "one long value many times": (lambda n: "A=" + "x" * 100_000 + "\n" + "".join(f"B{i}=${{A}}\n" for i in range(n)), 30, 60,
                                  "ENV_TEXT"),
}


@pytest.mark.parametrize("name", [".env", ".op.env"])
@pytest.mark.parametrize("form", sorted(ENV))
def test_an_env_file_that_costs_its_readers_more_than_its_length_is_named(tmp_path, form, name):
    """Hermes reads a profile's ``.env`` about thirty times a check, copies the names so far for each name, and fills in
    ``${...}`` from the lines before (the reading of this version; what references grow to was named as not covered). Red
    before: no finding. A file as people write one is none."""
    make, passes, fails, what = ENV[form]
    home = tmp_path / "members"
    home.mkdir()
    (home / name).write_text(make(passes), encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []
    (home / name).write_text(make(fails), encoding="utf-8")
    assert hermes_api.home_unreadable(home) == [(home / name, getattr(hermes_api, what))]
    assert hermes_api.COSTLY[getattr(hermes_api, what)][0] in restricted.home_blocked(home)[0]
    (home / name).write_text("# a comment with ${A} and 'a quote\nHOST=example.org\nexport OPENAI_BASE_URL=\"https://${HOST}/v1\"\n"
                             "KEY='-----BEGIN KEY-----\n" + ("x" * 64 + "\n") * 5_000 + "'\nBROKEN\nEMPTY=\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


def test_a_reference_counts_with_the_longest_value_it_can_stand_for(tmp_path):
    """Two thousand references of 540 bytes to one long value took the check 4 GB. Sixty-four are the most of a document."""
    home = tmp_path / "members"
    home.mkdir()
    (home / "config.yaml").write_text("k: ['${A}'" + ", '${A}'" * 40 + "]\n", encoding="utf-8")
    (home / ".env").write_text("A=" + "x" * 90_000 + "\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []
    (home / ".env").write_text("A=" + "x" * 110_000 + "\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == [(home / "config.yaml", hermes_api.ENV_TEXT)]


def test_a_check_that_takes_longer_than_it_is_reused_for_is_reused_all_the_same(world, monkeypatch):
    """The runtime hook stamped a check with the time before it, so one that took longer than ``CHECK_TTL`` counted as too
    old the moment it was done and ran again for every message. Red on 4.2.8: two checks. A change of the profile while
    it ran is still seen: the inputs are signed before it."""
    from dsp.policy import hooks

    clock, ran, during = [100.0], [], []

    def check(name, root):
        ran.append(name)
        clock[0] += 3 * hooks.CHECK_TTL
        for change in during:
            change()
        return restricted.ProfileCheck(name)
    monkeypatch.setattr(hooks.time, "monotonic", lambda: clock[0])
    monkeypatch.setattr(manage, "serves_members", lambda name, root: True)
    monkeypatch.setattr(manage, "check_member_profile", check)
    hooks._CHECKS.clear()
    assert hooks.member_profile_ok("members", world.root) and hooks.member_profile_ok("members", world.root)
    assert ran == ["members"]
    clock[0] += hooks.CHECK_TTL
    during.append(lambda: world.write("members", {"model": {"default": "changed"}}))
    assert hooks.member_profile_ok("members", world.root) and len(ran) == 2          # older than CHECK_TTL
    assert hooks.member_profile_ok("members", world.root) and len(ran) == 3          # changed while that one ran
