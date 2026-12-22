"""What the look at a member profile's home lets Hermes load costs time that grows with its length and not faster (#738,
point 2).

The check reads a profile's ``config.yaml`` about forty times (Hermes' left-core reading, its resolver, its view of the
file, the plugin's own copy) and runs in the gateway, for a member's message, at most every ten seconds; a scalar that
costs the square of its length costs that each time. The class, by what costs it: a number written long (base 60 among
them), keys that share a hash, a text Hermes' reference pattern tries again and again, and text an alias repeats. Without
Hermes here: PyYAML's two parsers and its loader stand in for ruamel's, which build the same values; the contract suite
measures Hermes' own readers over the same documents.
"""

from __future__ import annotations

import time

import pytest
from fakes.costly_yaml import COSTLY, ORDINARY, PRIME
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
    if where == "SKILL.md" and "\n---\n" in make(20_000):
        assert found == []                 # the document's own marker ends the frontmatter: Hermes parses what is before it
        return
    assert [where_ for where_, _what in found] == [path]
    assert found == [(path, getattr(hermes_api, what))]


@pytest.mark.parametrize("form", sorted(ORDINARY))
def test_an_ordinary_document_is_none(tmp_path, form):
    """What real files hold, and each bound itself."""
    for where in WHERE:
        home = tmp_path / where.replace("/", "-")
        _put(home, where, ORDINARY[form])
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
        assert "square of its length" in problems[0] \
            or "characters of text once its YAML aliases are expanded" in problems[0], problems
    lost = withdraw.lost_second_line("members", world.root)
    assert lost is not None and "beyond what the check reads (" in lost, lost
    assert hermes_api.bound_text(getattr(hermes_api, what)) != getattr(hermes_api, what)          # said in words


def test_the_copy_hermes_keeps_is_to_be_removed_not_edited(tmp_path):
    make, _what = COSTLY["base 60"]
    _put(tmp_path / "members", WHERE[-1], make(20_000))
    text, = restricted.home_blocked(tmp_path / "members")
    assert text.endswith("remove it (a copy Hermes keeps of config.yaml and falls back to when that breaks)"), text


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
                 "closed references": lambda n: "note: '" + "${A}" * (n // 4) + "'\n",
                 "many short numbers": lambda n: "note: [" + "1:20, " * (n // 6) + "1]\n"}
    for form, make in documents.items():
        assert seconds(make(160_000)) < 64 * max(seconds(make(10_000)), 1e-3), form
    aliases = "a: &a [" + ", ".join(["x"] * 100) + "]\nb: [" + ", ".join(["*a"] * 900) + "]\n"
    assert hermes_api._yaml_shape(aliases) is None and seconds(aliases) < 0.5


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


@pytest.mark.parametrize("text, number", [
    (str(PRIME), PRIME), (f"-{PRIME}", -PRIME), (f"+{PRIME}", PRIME), ("2_305_843_009_213_693_951", PRIME),
    (hex(PRIME), PRIME), (bin(PRIME), PRIME), ("0" + oct(PRIME)[2:], PRIME), ("1:20:30", 4830), ("017", 15), ("0", 0),
])
def test_whole_numbers_are_read_as_yaml_1_1_reads_them(text, number):
    yaml = pytest.importorskip("yaml")
    assert hermes_api._whole(text) == number == yaml.safe_load(text)
