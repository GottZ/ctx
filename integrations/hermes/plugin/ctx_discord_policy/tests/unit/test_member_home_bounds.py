"""What a member profile's home holds can fail that profile's check, never stall it, run it without bound or end the
run for every other profile (the review bot on PR #714 at 280af5c4, swept as a class).

The bot's case: on Python 3.11 ``os.walk`` recurses, and a ``skills/`` tree deeper than the interpreter's recursion
limit raised ``RecursionError`` in the look at the home, which ``apply`` ran outside its handling of one profile: the
whole run ended before the default profile's file took out the members of a paused server (executed on 3.11 at
280af5c4; on 3.14 the same tree took 16 s to look at, quadratic in its depth). The class: whatever the home holds
(very deep or very wide trees, loops of links and links that fan out, files that are no regular file, too large, or
named in bytes that are no UTF-8, YAML that expands without end, JSON nested too deep), the check of that profile ends
with a finding, Hermes is not asked where it would walk, read or expand it without a bound, and every other profile's
check and the default profile's removals go on. No Hermes needed; the contract suite repeats the Hermes side.
"""

from __future__ import annotations

import json
import os
import sys
import threading
import time

import pytest
import yaml
from fakes.managed_world import member_profile_config
from unit.test_manage import BOT, GUILD, OP, ROLE, roles, world  # noqa: F401  (fixture)

from dsp import hermes_api, manage
from dsp.managed import restricted, workspace

GUILD2, ROLE2 = "200000000000000002", "300000000000000002"
GUILD3, ROLE3 = "200000000000000003", "300000000000000003"
LIMIT = 120.0           # seconds a case may take before it counts as stalled (each takes about a second)


def _in_time(fn, limit=LIMIT):
    """``fn()`` in a thread; its result, or the error it raised. Fails when it has not ended after ``limit`` seconds."""
    box: dict = {}

    def run():
        try:
            box["value"] = fn()
        except BaseException as exc:     # noqa: BLE001 -- handed to the test
            box["error"] = exc
    thread = threading.Thread(target=run, daemon=True)
    thread.start()
    thread.join(limit)
    assert not thread.is_alive(), f"still running after {limit} s: the check stalled"
    if "error" in box:
        raise box["error"]
    return box.get("value")


def _deep(base, depth):
    """``depth`` folders, one in the other, under ``base`` (``os.makedirs`` recurses itself)."""
    path = str(base)
    os.makedirs(path, exist_ok=True)
    for _ in range(depth):
        path = os.path.join(path, "d")
        os.mkdir(path)
    return path


def _bomb(levels=7, fan=10) -> str:
    """YAML whose aliases repeat a list ``fan`` times per level: 393 bytes, 10 million values expanded."""
    lines = ["model:", "  default: m", "a0: &a0 [x, x, x, x, x, x, x, x, x, x]"]
    lines += [f"a{i}: &a{i} [" + ", ".join([f"*a{i - 1}"] * fan) + "]" for i in range(1, levels)]
    return "\n".join(lines) + "\n"


def _fan_out(skills, levels=24):
    """Folders that link twice to the next one: no loop, but 2**levels paths through links."""
    for i in range(levels):
        (skills / f"f{i}").mkdir(parents=True, exist_ok=True)
    for i in range(levels - 1):
        for name in ("l1", "l2"):
            (skills / f"f{i}" / name).symlink_to(skills / f"f{i + 1}", target_is_directory=True)


def _wide(folder, count):
    folder.mkdir(parents=True, exist_ok=True)
    for i in range(count):
        (folder / f"e{i}").touch()


def _large(path):
    path.parent.mkdir(parents=True, exist_ok=True)
    with open(path, "wb") as out:          # sparse: no disk space
        out.truncate(hermes_api.SMALL_FILE_LIMIT + 1)


# name -> (how the home is spoiled, the words its finding has)
CASES = {
    "deep skills tree": (lambda h: _deep(h / "skills", 1200), "folders more than 32 deep"),
    "wide skills folder": (lambda h: _wide(h / "skills" / "many", hermes_api.HOME_ENTRIES + 1), "holds more entries than the check looks at"),
    "wide plugins folder": (lambda h: [(h / "plugins" / f"p{i}").mkdir()
                                       for i in range(hermes_api.HOME_ENTRIES + 1)], "holds more entries than the check looks at"),
    "wide weixin logins": (lambda h: _wide(h / "weixin" / "accounts", hermes_api.HOME_ENTRIES + 1), "holds more entries than the check looks at"),
    "loop of links": (lambda h: ((h / "skills" / "a").mkdir(parents=True),
                                 (h / "skills" / "a" / "up").symlink_to(h / "skills", target_is_directory=True)),
                      "is a link to a folder it is in"),
    "links that fan out": (lambda h: _fan_out(h / "skills"), "holds more entries than the check looks at"),
    "link to the root folder": (lambda h: ((h / "skills").mkdir(exist_ok=True),
                                           (h / "skills" / "all").symlink_to("/", target_is_directory=True)),
                                "skills"),
    "large SKILL.md": (lambda h: _large(h / "skills" / "notes" / "SKILL.md"), "is larger than 1048576 bytes"),
    "large auth.json": (lambda h: _large(h / "auth.json"), "is larger than 1048576 bytes"),
    "FIFO SKILL.md": (lambda h: ((h / "skills" / "notes").mkdir(parents=True),
                                 os.mkfifo(h / "skills" / "notes" / "SKILL.md")), "is a FIFO"),
    "alias bomb config.yaml": (lambda h: (h / "config.yaml").write_text(_bomb(), encoding="utf-8"),
                               "holds more than 100000 values once its YAML aliases are expanded"),
    "config.yaml holds itself": (lambda h: (h / "config.yaml").write_text("model: {default: m}\na: &a [*a]\n",
                                                                         encoding="utf-8"),
                                 "values once its YAML aliases are expanded"),
    "deep gateway.json": (lambda h: (h / "gateway.json").write_text("[" * 200_000 + "]" * 200_000,
                                                                    encoding="utf-8"),
                          "gateway.json cannot be read (RecursionError)"),
    "deep cron/jobs.json": (lambda h: ((h / "cron").mkdir(exist_ok=True),
                                       (h / "cron" / "jobs.json").write_text("[" * 200_000 + "]" * 200_000,
                                                                             encoding="utf-8")),
                            "jobs.json cannot be read"),
}


def _three_servers(world):
    """GUILD on ``members`` (spoiled by a case), GUILD2 on ``members2`` (sound, the general member profile: the first
    activated), GUILD3 on ``fresh``; all let in."""
    world.make_profile("members2", member_profile_config())
    world.make_profile("fresh", member_profile_config())
    for guild, role, profile in ((GUILD2, ROLE2, "members2"), (GUILD, ROLE, "members"), (GUILD3, ROLE3, "fresh")):
        manage.activate(BOT, guild, by=OP, member_role=role, members_profile=profile, root=world.root)
    world.restart()
    for guild in (GUILD, GUILD2, GUILD3):
        manage.finish(BOT, guild, by=OP, root=world.root)
    assert {ROLE, ROLE2, ROLE3} <= set(roles(world))


@pytest.mark.parametrize("case", sorted(CASES))
def test_a_spoiled_member_home_fails_its_profile_and_the_run_still_takes_members_out(world, case):
    """A member profile spoiled by ``case`` beside a sound one and beside a server whose pause is due: the pause takes
    its server's members out, the sound profile's members stay, the spoiled profile fails with a finding that names
    what is wrong (its server's members are taken out, fail closed), and nothing stalls or raises. Red before
    (280af5c4): on 3.11 the deep tree ended the run with RecursionError and the pause's members stayed; on both
    interpreters most cases were no finding, or took without bound, or ended the check with an error."""
    _three_servers(world)
    make, words = CASES[case]
    make(world.home("members"))
    started = time.monotonic()
    report = _in_time(lambda: manage.pause(BOT, GUILD3, by=OP, root=world.root))
    took = time.monotonic() - started
    assert ROLE3 not in roles(world), "the pause of another server did not take its members out"
    assert ROLE2 in roles(world), "a server on a sound member profile lost its members"
    assert ROLE not in roles(world), "the spoiled member profile's server stayed let in"
    found = report.checks["members"].problems
    assert any(words in p for p in found), found
    assert report.checks["members2"].ok, report.checks["members2"].problems
    assert took < 60, f"the run took {took:.1f} s"
    for text in found:
        text.encode("utf-8")                # every finding can be printed and sent


@pytest.mark.parametrize("case", sorted(CASES))
def test_a_spoiled_member_home_fails_its_check_in_time_and_hermes_is_not_asked(world, monkeypatch, case):
    """The check alone (the CLI's check-profile, /policy, the settings page, the runtime hook all ask it): a finding,
    in time, and where the look at the home finds the case, Hermes' resolver and skill finder are not asked."""
    asked = []
    monkeypatch.setattr(hermes_api, "effective_discord_toolsets", lambda *a, **k: asked.append("resolver"))
    monkeypatch.setattr(hermes_api, "skill_names", lambda *a, **k: asked.append("skills"))
    make, words = CASES[case]
    make(world.home("members"))
    for prepared in (False, True):
        result = _in_time(lambda: manage.check_member_profile("members", world.root, prepared=prepared))
        assert not result.ok and any(words in p for p in result.problems), result.problems
    if not case.startswith("deep ") or case == "deep skills tree":
        assert asked == [], asked


def test_a_check_that_ends_in_an_error_fails_that_profile_only(world, monkeypatch):
    """Whatever the check of one profile raises, every reader through ``manage.check_member_profile`` gets a failed
    check for it and goes on: the profiles that can be chosen still lists the others."""
    world.make_profile("members2", member_profile_config())
    real = restricted.check_with_config

    def check(name, *args, **kwargs):
        if name == "members":
            raise RecursionError("maximum recursion depth exceeded")
        return real(name, *args, **kwargs)
    monkeypatch.setattr(restricted, "check_with_config", check)
    result = manage.check_member_profile("members", world.root)
    assert result.problems == ("the check could not be completed (RecursionError: maximum recursion depth exceeded)",)
    choice = manage.eligible_profiles(world.root)
    assert "members2" in choice.eligible and "members" not in choice.eligible, choice
    assert any(name == "members" and "RecursionError" in why for name, why, _n in choice.others), choice


def test_an_error_in_the_look_at_one_home_fails_that_profile_and_the_run_goes_on(world, monkeypatch):
    """Anything the look at a member's home raises in an apply (here: as the bot's case did on 3.11) leaves that
    profile unprepared and the run goes on to the default profile's removals."""
    _three_servers(world)
    real = restricted.home_blocked

    def blocked(home):
        if home == world.home("members"):
            raise RecursionError("maximum recursion depth exceeded")
        return real(home)
    monkeypatch.setattr(restricted, "home_blocked", blocked)
    report = manage.pause(BOT, GUILD3, by=OP, root=world.root)
    assert ROLE3 not in roles(world) and ROLE2 in roles(world) and ROLE not in roles(world), roles(world)
    assert any("its home cannot be looked at (RecursionError" in p for p in report.checks["members"].problems), \
        report.checks["members"].problems


@pytest.mark.parametrize("where", ["prepare", "working directory"])
def test_an_error_while_one_profile_is_prepared_fails_that_profile_and_the_run_goes_on(world, monkeypatch, where):
    """An apply prepares each member profile (its wish: Hermes' resolver and skill list) and looks at its working
    directory before it decides anything: an error there other than the plugin's own refusals (here RecursionError,
    as Hermes' readers raise on a nested file) leaves that profile unprepared, and the run goes on to the default
    profile's removals. Red before: only ConfigNotWritable, ValueError and OSError were caught while preparing, and
    nothing around the look at the working directory: the run ended."""
    from dsp.managed import prepare

    _three_servers(world)
    home = world.home("members")
    if where == "prepare":
        real = prepare.member

        def member(profile, home_, record):
            if profile == "members":
                raise RecursionError("maximum recursion depth exceeded")
            return real(profile, home_, record)
        monkeypatch.setattr(prepare, "member", member)
        words = "config.yaml cannot be prepared (RecursionError"
    else:
        real = workspace.inspect

        def inspect(home_):
            if home_ == home:
                raise RecursionError("maximum recursion depth exceeded")
            return real(home_)
        monkeypatch.setattr(workspace, "inspect", inspect)
        monkeypatch.setattr(restricted.workspace, "inspect", inspect)
        words = "its working directory cannot be looked at (RecursionError"
    report = manage.pause(BOT, GUILD3, by=OP, root=world.root)
    assert ROLE3 not in roles(world) and ROLE2 in roles(world) and ROLE not in roles(world), roles(world)
    assert any(words in p for p in report.checks["members"].problems), report.checks["members"].problems


def test_the_look_at_a_home_is_bounded_and_needs_no_recursion(tmp_path):
    """A tree as deep as a path can name is no recursion and no quadratic cost: the walk stops at 33 folders. Red
    before: ``os.walk`` recursed (RecursionError on 3.11) and the walk took 16 s for 1 200 folders on 3.14."""
    home = tmp_path / "members"
    _deep(home / "skills", 1500)
    started = time.monotonic()
    found = _in_time(lambda: hermes_api.home_unreadable(home))
    assert found == [(home / "skills", hermes_api.TOO_DEEP)], found
    assert time.monotonic() - started < 5
    _deep(tmp_path / "ok" / "skills", hermes_api.HOME_DEPTH)
    assert hermes_api.home_unreadable(tmp_path / "ok") == []


def test_every_path_a_link_makes_is_counted_and_each_entry_listed_once(tmp_path, monkeypatch):
    """Hermes' walk follows a link to a folder each time it meets one (from 1.0.4 on it skips only a link to a folder
    it is in), so the look counts each path through links, and lists each folder entry against the bound; a folder
    two links reach is walked twice."""
    home = tmp_path / "members"
    shared = tmp_path / "shared"
    shared.mkdir()
    (shared / "SKILL.md").write_text("x", encoding="utf-8")
    (home / "skills").mkdir(parents=True)
    for name in ("a", "b"):
        (home / "skills" / name).symlink_to(shared, target_is_directory=True)
    paths = hermes_api.home_paths(home)
    assert home / "skills" / "a" / "SKILL.md" in paths and home / "skills" / "b" / "SKILL.md" in paths
    monkeypatch.setattr(hermes_api, "HOME_ENTRIES", 3)       # skills/a, skills/b, a/SKILL.md: the fourth is too many
    assert hermes_api.home_unreadable(home) == [(home / "skills", hermes_api.TOO_MANY)]


def test_a_folder_that_vanishes_while_it_is_walked_is_passed_over_and_one_that_cannot_be_listed_is_named(tmp_path, monkeypatch):
    """As Hermes' walk passes over a folder that is gone meanwhile, so does the look: no error, no finding. One that is there
    and cannot be listed Hermes' walk passes over too, but it also opens files of ``skills/`` by names it keeps."""
    home = tmp_path / "members"
    (home / "skills" / "gone").mkdir(parents=True)
    (home / "skills" / "kept" / "notes").mkdir(parents=True)
    (home / "skills" / "kept" / "notes" / "SKILL.md").write_text("x", encoding="utf-8")
    real = os.scandir

    def scandir(path="."):
        if str(path).endswith("gone"):
            os.rmdir(path)
            raise FileNotFoundError(2, "No such file or directory", str(path))
        if str(path).endswith("kept"):
            raise PermissionError(13, "Permission denied", str(path))
        return real(path)
    monkeypatch.setattr(os, "scandir", scandir)
    assert hermes_api.home_unreadable(home) == [(home / "skills" / "kept", hermes_api.UNLISTED)]
    assert all("notes" not in str(p) for p in hermes_api.home_paths(home))


def test_large_files_hermes_does_not_read_are_no_finding(tmp_path):
    """Only files Hermes reads whole count against the size bound: a skill's reference or asset may be large (one of
    Hermes' optional skills ships a 1.03 MB reference)."""
    home = tmp_path / "members"
    _large(home / "skills" / "unsloth" / "references" / "llms-full.md")
    _large(home / "auth.lock")
    assert hermes_api.home_unreadable(home) == []


def test_a_name_that_is_no_utf8_is_shown_so_that_every_writer_takes_it(world):
    """A file name in bytes that are no UTF-8 is a string with lone surrogates in Python, which a UTF-8 writer refuses
    (the CLI's print, a Discord message): every finding that names one shows its bytes as ``\\xNN``. Red before:
    ``UnicodeEncodeError`` when the finding was printed."""
    home = world.home("members")
    (home / "skills").mkdir(exist_ok=True)
    os.mkfifo(os.path.join(os.fsencode(home / "skills"), b"bad\xffname"))
    os.mkdir(os.path.join(os.fsencode(home / "plugins"), b"plug\xfe"))
    for result in (restricted.check("members", world.root), manage.check_member_profile("members", world.root)):
        assert result.problems and any("bad\\xffname is a FIFO" in p for p in result.problems), result.problems
        for text in result.problems:
            text.encode("utf-8")
    os.unlink(os.path.join(os.fsencode(home / "skills"), b"bad\xffname"))
    found = restricted.check("members", world.root).problems
    assert any("plug\\xfe" in p for p in found), found
    for text in found:
        text.encode("utf-8")
    folder = workspace.path(home)
    os.mkdir(os.path.join(os.fsencode(folder), b"x\xff"))
    state, why = workspace.inspect(home)
    assert state == workspace.BAD and "x\\xff" in why, why
    why.encode("utf-8")


def test_the_working_directory_is_not_listed_whole(world, monkeypatch):
    """A working directory filled with entries is not listed whole to find that it is not empty. Red before: all 500
    names were read."""
    folder = workspace.path(world.home("members"))
    for i in range(500):
        os.mkdir(os.path.join(folder, f"e{i}"))
    listed = []
    real = os.scandir

    class Counting:
        def __init__(self, path):
            self.inner = real(path)

        def __enter__(self):
            return self

        def __exit__(self, *exc):
            self.inner.close()

        def __iter__(self):
            for entry in self.inner:
                listed.append(entry.name)
                yield entry
    real_listdir = os.listdir

    def listdir(path="."):
        names = real_listdir(path)
        listed.extend(names)
        return names
    monkeypatch.setattr(os, "scandir", Counting)
    monkeypatch.setattr(os, "listdir", listdir)
    state, why = workspace.inspect(world.home("members"))
    assert state == workspace.BAD and ", ..." in why, why
    assert len(listed) <= 5, len(listed)


def test_a_folder_is_not_listed_whole_to_see_whether_a_check_still_holds(tmp_path, monkeypatch):
    """Whether a check can be reused is asked with every message, and lists the folders whose times moved: of the first
    entries only, and one with more keeps saying so (the check fails such a home)."""
    from dsp.managed import seen

    monkeypatch.setattr(seen, "MOST", 5)
    listed = []
    real = os.scandir

    class Counted:
        def __init__(self, folder):
            self.found = real(folder)

        def __enter__(self):
            return self

        def __exit__(self, *exc):
            self.found.close()

        def __iter__(self):
            for entry in self.found:
                listed.append(entry.name)
                yield entry
    monkeypatch.setattr(seen, "_scandir", Counted)
    folder = tmp_path / "plugins"
    _wide(folder, 9)
    assert seen.listing(folder) == "more than 5" and len(listed) == 6, listed
    _wide(tmp_path / "few", 3)
    before = seen.listing(tmp_path / "few")
    (tmp_path / "few" / "another").mkdir()
    assert "more" not in before and seen.listing(tmp_path / "few") not in (before, "more than 5")


def test_the_plain_copy_of_a_document_is_bounded_and_needs_no_recursion():
    """``to_plain`` copies what an alias repeats each time it stands (as Hermes' own load does), so a few hundred bytes
    of aliases would be millions of values: it stops at ``PLAIN_VALUES`` and on a document that holds itself, and a
    deep document needs no recursion. Red before: the bomb took 2.6 s at 10 million values and grew tenfold per level;
    a document that holds itself, or nests deeper than the recursion limit, raised RecursionError."""
    import yaml

    bomb = yaml.safe_load(_bomb(levels=9))                      # a billion values
    with pytest.raises(ValueError, match="more than"):
        _in_time(lambda: hermes_api.to_plain(bomb), limit=30)
    selfish = yaml.safe_load("a: &a [1, *a]\n")
    with pytest.raises(ValueError, match="holds itself"):
        hermes_api.to_plain(selfish)
    deep: list = []
    node = deep
    for _ in range(sys.getrecursionlimit() * 3):
        node.append([])
        node = node[0]
    assert isinstance(hermes_api.to_plain({"a": deep}), dict)
    shared = [1, 2]
    assert hermes_api.to_plain({"x": shared, "y": shared, 3: (4, {"z": None})}) == \
        {"x": [1, 2], "y": [1, 2], "3": [4, {"z": None}]}


def test_a_member_file_the_hook_reads_cannot_stall_it(tmp_path):
    """``read_yaml_cached`` (the runtime hook, the copy of the plugin in a member profile, the manifests the check
    reads) opens without blocking: a FIFO answers None at once. Red before: it waited for a writer."""
    fifo = tmp_path / "config.yaml"
    os.mkfifo(fifo)
    assert _in_time(lambda: hermes_api.read_yaml_cached(fifo), limit=10) is None
    (tmp_path / "bomb.yaml").write_text(_bomb(levels=9), encoding="utf-8")
    assert _in_time(lambda: hermes_api.read_yaml_cached(tmp_path / "bomb.yaml"), limit=30) is None


def test_json_files_nested_too_deep_are_findings_not_errors(tmp_path):
    """``gateway.json`` and ``cron/jobs.json`` nested deeper than the parser takes: a finding each, not an error that
    ends the check. Red before: RecursionError out of the check."""
    home = tmp_path / "members"
    (home / "cron").mkdir(parents=True)
    for name in ("gateway.json", "cron/jobs.json"):
        (home / name).write_text("[" * 200_000 + "]" * 200_000, encoding="utf-8")
    assert "cannot be read (RecursionError)" in restricted._gateway_json_problems(home)[0]
    assert "cannot be read" in restricted._cron_problems(home)[0]


def test_the_bounds_hold_a_real_profile_with_room(tmp_path):
    """The profiles of a gateway in use held up to 909 entries under skills/, 8 deep (measured 2026-12-18); Hermes'
    bundled and optional skills about 1 600: well inside the bounds."""
    assert hermes_api.HOME_ENTRIES >= 10 * 909 and hermes_api.HOME_DEPTH >= 4 * 8
    home = tmp_path / "members"
    for i in range(1600):
        (home / "skills" / f"s{i % 40}" / "references").mkdir(parents=True, exist_ok=True)
        (home / "skills" / f"s{i % 40}" / "references" / f"r{i}.md").write_text("x", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []
    (home / "config.yaml").write_text(json.dumps({"model": {"default": "m"}, "x": list(range(5000))}),
                                      encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


@pytest.mark.parametrize("folder", ["plugins", "weixin/accounts"])
def test_the_bound_holds_for_skills_plugins_and_saved_logins_together(tmp_path, monkeypatch, folder):
    """One bound for the whole look: entries of ``plugins/`` or ``weixin/accounts/`` count with those under
    ``skills/``, so a home cannot spread its entries over the folders. (Mutants of the fourth round's review: either
    folder counted on its own budget passed the other tests.)"""
    monkeypatch.setattr(hermes_api, "HOME_ENTRIES", 12)
    home = tmp_path / "members"
    _wide(home / folder, 6)
    _wide(home / "skills" / "many", 4)               # skills/many and 4 files: 5 entries, 11 with the other folder,
    found = hermes_api.home_unreadable(home)         # 13 with the top of the home (4.2.5: its YAML is looked at)
    assert found == [(home / "skills", hermes_api.TOO_MANY)], found
    monkeypatch.setattr(hermes_api, "HOME_ENTRIES", 13)
    assert hermes_api.home_unreadable(home) == []


def test_the_timer_does_not_read_a_member_config_larger_than_the_check_reads(world):
    """The withdrawal's timer reads a let-in server's member profile with Hermes' reader at every interval: a
    ``config.yaml`` larger than the check reads counts as one it cannot read (the server's members are taken out,
    as for a missing file), and Hermes' reader is not run on it. Red before: the file was read whole every interval."""
    from dsp.managed import withdraw

    path = world.home("members") / "config.yaml"
    text = path.read_text(encoding="utf-8")
    assert withdraw.lost_second_line("members", world.root) is None
    path.write_text("# " + "x" * hermes_api.SMALL_FILE_LIMIT + "\n" + text, encoding="utf-8")
    why = withdraw.lost_second_line("members", world.root)
    assert why == (f"its config.yaml is beyond what the check reads (larger than {hermes_api.SMALL_FILE_LIMIT} bytes): it "
                   "counts as one that cannot be read"), why


def test_the_settings_page_reads_nothing_of_a_home_the_check_does_not_ask_hermes_about(world, monkeypatch):
    """The settings page's suggestions read each member profile's configuration and ``.env``: a home the check stops
    at (here: aliases that expand to more values than the check lets Hermes read) is passed over, and an error in one
    profile leaves the others' suggestions. Red before: the page read and expanded the file, and an error ended the
    page."""
    from dsp.web import member_profiles

    _three_servers(world)
    (world.home("members") / "config.yaml").write_text(_bomb(levels=5), encoding="utf-8")   # 111 111 values
    read = []
    real = restricted.effective_findings

    def effective(config, home, *args, **kwargs):
        read.append(str(home))
        return real(config, home, *args, **kwargs)
    monkeypatch.setattr(restricted, "effective_findings", effective)
    real_env = restricted.env_check

    def env_check(home, *args, **kwargs):
        if home == world.home("fresh"):
            raise RecursionError("maximum recursion depth exceeded")
        return real_env(home, *args, **kwargs)
    monkeypatch.setattr(restricted, "env_check", env_check)
    body = _in_time(lambda: member_profiles.key_suggestions(world.root))
    assert "suggestions" in body
    assert str(world.home("members")) not in read and str(world.home("members2")) in read, read


# ── the independent review of the fourth round (at fdf723d1) ────────────────────────────────────────────

def _c_loader(monkeypatch):
    """Hermes' YAML loader (``hermes_yaml.safe_load``) as it behaves on Python 3.11 to 3.13: its C parser ends the
    process on a document nested about 50 000 deep (executed: exit 139). Here: SystemExit beyond 1 000 brackets in a
    row, which no ``except Exception`` catches, so a test fails where the check hands it such a document."""
    import types

    import yaml

    def safe_load(text):
        text = text.decode("utf-8-sig") if isinstance(text, bytes) else text
        depth = run = 0
        for ch in text:
            run = run + 1 if ch in "[{" else 0
            depth = max(depth, run)
        if depth > 1000:
            raise SystemExit("the C parser ended the process (simulated)")
        return yaml.safe_load(text)
    module = types.ModuleType("hermes_yaml")
    module.safe_load = safe_load
    monkeypatch.setitem(sys.modules, "hermes_yaml", module)


DEEP = "[" * 50_000 + "]" * 50_000


@pytest.mark.parametrize("where", ["config.yaml", "manifest", "SKILL.md", "DESCRIPTION.md"])
def test_yaml_nested_deeper_than_the_check_lets_hermes_parse_is_a_finding_before_any_c_parser_sees_it(
        world, monkeypatch, where):
    """The independent review of this round (finding 1, blocker on 3.11 to 3.13): ``x: [[[...]]]`` 50 000 deep in a
    file of the member profile's home that Hermes' loader parses ended the whole process (executed on 3.11.15, 3.12.13,
    3.13.14 with ruamel's C parser), and the look at ``config.yaml`` of this round handed it to that loader first. The
    look now reads each such document with a parser written in Python, events only, and stops at 100 levels; the check
    and the apply answer with the finding, and no C parser sees the document. Red before: the simulated C parser ended
    the test."""
    _c_loader(monkeypatch)
    home = world.home("members")
    if where == "config.yaml":
        path, text = home / "config.yaml", (home / "config.yaml").read_text(encoding="utf-8") + "x: " + DEEP + "\n"
    elif where == "manifest":
        path, text = home / "plugins" / "other" / "plugin.yaml", "name: other\nx: " + DEEP + "\n"
    else:
        path, text = home / "skills" / "notes" / where, "---\nname: notes\nx: " + DEEP + "\n---\nbody\n"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    result = _in_time(lambda: manage.check_member_profile("members", world.root))
    assert result.problems == (restricted._blocked_text(path, hermes_api.TOO_NESTED, ""),), result.problems
    assert "nested more than 100 deep" in result.problems[0]
    report = _in_time(lambda: manage.reconcile(BOT, root=world.root, dry_run=True))
    assert report.checks.get("members") is None or not report.checks["members"].ok


def test_a_skill_frontmatter_whose_aliases_expand_is_a_finding_and_hermes_skill_finder_is_not_asked(world, monkeypatch):
    """Finding 3 of the review: 514 bytes of frontmatter with anchors ten wide over eight levels made Hermes' skill finder
    take 20 s and more (``skill_matches_platform`` writes each platform as text, expanding the aliases), after which the
    check passed. Every frontmatter Hermes reads is counted like ``config.yaml``; Hermes is not asked."""
    asked = []
    monkeypatch.setattr(hermes_api, "skill_names", lambda *a, **k: asked.append("skills"))
    lines = ["---", "name: notes", "description: d", "a0: &a0 [x, x, x, x, x, x, x, x, x, x]"]
    lines += [f"a{i}: &a{i} [" + ", ".join([f"*a{i - 1}"] * 10) + "]" for i in range(1, 8)]
    lines += ["platforms: [*a7, *a7, *a7, *a7]", "---", "body"]
    path = world.home("members") / "skills" / "notes" / "SKILL.md"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("\n".join(lines) + "\n", encoding="utf-8")
    result = _in_time(lambda: restricted.check("members", world.root))
    assert result.problems == (restricted._blocked_text(path, hermes_api.TOO_MANY_VALUES, ""),), result.problems
    assert asked == []


def test_many_aliases_of_a_part_under_the_bound_are_counted_without_expanding_them(tmp_path):
    """Twenty aliases of a part of 49 000 values: a million values expanded, counted from the parser's events in one
    pass (the review's mutant without the reuse of a counted part survived the earlier tests); the part and one alias
    of it, 98 000 values, pass (a mapping: a list as long costs Hermes' writer far more, ``HOME_COPIED``)."""
    home = tmp_path / "members"
    home.mkdir()
    part = "p: &p {" + ", ".join(f"k{i}: x" for i in range(24_500)) + "}\n"
    (home / "config.yaml").write_text(part + "q: [" + ", ".join(["*p"] * 20) + "]\n", encoding="utf-8")
    started = time.monotonic()
    assert hermes_api.home_unreadable(home) == [(home / "config.yaml", hermes_api.TOO_MANY_VALUES)]
    assert time.monotonic() - started < 30
    (home / "config.yaml").write_text(part + "q: [*p]\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


def test_a_skill_folder_hermes_walks_outside_the_home_is_looked_at_before_hermes_is_asked(world, monkeypatch, tmp_path):
    """Finding 2 of the review: ``skills.external_dirs`` (a locked key, a finding of its own) named a folder of links
    that fan out; the check still asked Hermes' skill finder, which walked it without end, and so did the apply: a
    pause in the same run was never written (executed on main and 1.0.5). Every folder Hermes' finder walks for the
    profile (``skill_search_dirs``, here stood in for) is looked at under the same bound first; the skill list is not
    asked, the profile fails, and the run goes on."""
    _three_servers(world)
    tree = tmp_path / "notes-tree"
    _fan_out(tree)
    monkeypatch.setattr(hermes_api, "_skill_roots",
                        lambda home: [home / "skills", tree] if home == world.home("members") else [home / "skills"])
    result = _in_time(lambda: restricted.check("members", world.root))
    assert any("holds more entries than the check looks at" in p and "for its skills" in p
               for p in result.problems), result.problems
    report = _in_time(lambda: manage.pause(BOT, GUILD3, by=OP, root=world.root))
    assert ROLE3 not in roles(world) and ROLE2 in roles(world) and ROLE not in roles(world), roles(world)
    assert not report.checks["members"].ok


def test_the_files_hermes_reads_whole_are_bounded_together(tmp_path):
    """Hermes reads every SKILL.md whole: thousands of files of a megabyte each are minutes of reading although each is
    within its own bound. Together they may hold 32 MiB (a real profile: 1.3 MB)."""
    home = tmp_path / "members"
    for i in range(hermes_api.HOME_READ_BYTES // hermes_api.SMALL_FILE_LIMIT + 1):
        _large(home / "skills" / f"s{i}" / "SKILL.md")
        os.truncate(home / "skills" / f"s{i}" / "SKILL.md", hermes_api.SMALL_FILE_LIMIT)
    found = hermes_api.home_unreadable(home)
    assert len(found) == 1 and found[0][1] == hermes_api.TOO_MUCH, found


def test_the_depth_bound_is_exact_and_the_saved_logins_are_bounded_on_their_own_look(tmp_path):
    """32 folders below skills/ pass, 33 do not (a mutant one off survived the earlier tests); the left-core reading's
    own look (``left_core_unreadable``, asked again before Hermes' left-core predicate) names a folder of saved logins
    beyond the bound instead of raising."""
    home = tmp_path / "members"
    _deep(home / "skills", hermes_api.HOME_DEPTH + 1)
    assert hermes_api.home_unreadable(home) == [(home / "skills", hermes_api.TOO_DEEP)]
    other = tmp_path / "other"
    _wide(other / "weixin" / "accounts", hermes_api.HOME_ENTRIES + 1)
    assert hermes_api.left_core_unreadable(other) == [(other / "weixin" / "accounts", hermes_api.TOO_MANY)]


def test_a_large_description_md_is_a_finding_and_a_config_that_holds_itself_reads_as_unreadable(world):
    """``DESCRIPTION.md`` is read whole by Hermes when it builds a prompt: bounded like ``SKILL.md`` (the review's
    mutant without it survived). ``read_config_plain`` answers None for a ``config.yaml`` that holds itself, as for any
    file it cannot read, instead of raising (a mutant without that survived)."""
    home = world.home("members")
    _large(home / "skills" / "cat" / "DESCRIPTION.md")
    assert hermes_api.home_unreadable(home) == [(home / "skills" / "cat" / "DESCRIPTION.md", hermes_api.TOO_LARGE)]
    os.unlink(home / "skills" / "cat" / "DESCRIPTION.md")
    (home / "config.yaml").write_text("model: {default: m}\na: &a [1, *a]\n", encoding="utf-8")
    assert hermes_api.read_config_plain(home) is None


def test_the_plugin_hands_hermes_loader_no_yaml_nested_too_deep(tmp_path, monkeypatch):
    """``read_yaml_cached`` (the runtime hook, the member profile's own copy of the plugin, the manifests the check
    reads) and ``yaml_mapping`` (the good copy an apply keeps of a member profile's file) answer None for YAML nested
    deeper than Hermes' loader takes on Python 3.11 to 3.13, without handing it to that loader."""
    _c_loader(monkeypatch)
    path = tmp_path / "config.yaml"
    path.write_text("x: " + DEEP + "\n", encoding="utf-8")
    assert hermes_api.read_yaml_cached(path) is None
    assert hermes_api.yaml_mapping(path.read_bytes()) is None
    path.write_text("x: [[1]]\n", encoding="utf-8")
    assert hermes_api.read_yaml_cached(path) == {"x": [[1]]}


def test_the_yaml_the_look_parses_is_bounded_together_and_hermes_skill_folders_share_one_bound(world, monkeypatch,
                                                                                              tmp_path):
    """The YAML the look parses (``config.yaml``, manifests, frontmatter) is bounded together (``HOME_YAML_BYTES``;
    each document on its own is within 1 MiB), and the folders Hermes' skill finder walks share one bound of entries."""
    home = world.home("members")
    parsed = [home / "config.yaml"] + sorted((home / "plugins").glob("*/plugin.y*ml"))
    real = hermes_api.HOME_YAML_BYTES
    monkeypatch.setattr(hermes_api, "HOME_YAML_BYTES", sum(len(p.read_text(encoding="utf-8")) for p in parsed) + 10)
    path = home / "skills" / "notes" / "SKILL.md"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("---\nname: notes\ndescription: " + "d" * 40 + "\n---\nbody\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == [(path, hermes_api.TOO_MUCH)]
    monkeypatch.setattr(hermes_api, "HOME_YAML_BYTES", real)
    assert hermes_api.home_unreadable(home) == []
    monkeypatch.setattr(hermes_api, "HOME_ENTRIES", 10)
    one, two = tmp_path / "one", tmp_path / "two"
    _wide(one, 6)
    _wide(two, 6)
    monkeypatch.setattr(hermes_api, "_skill_roots", lambda home_: [one, two])
    assert hermes_api.skill_roots_unreadable(home) == [(two, hermes_api.TOO_MANY)]
    monkeypatch.setattr(hermes_api, "_skill_roots", lambda home_: [one])
    assert hermes_api.skill_roots_unreadable(home) == []


@pytest.mark.parametrize("target", ["/proc/self/status", "/sys/kernel/mm/transparent_hugepage/enabled", "/dev/null"])
def test_a_file_hermes_reads_whole_that_a_link_takes_into_proc_sys_or_dev_is_a_finding(tmp_path, target):
    """Re-sweep after the review: a link from a file Hermes reads whole into ``/proc``, ``/sys`` or ``/dev`` reaches
    files that look regular and can be read without end or wait (``/proc/kmsg`` waits for the kernel's next message,
    a link to it passed the look as a regular file of size 0). A finding of its own; other files of a skill may link
    anywhere."""
    if not os.path.exists(target):
        pytest.skip(f"{target} is not on this system")
    home = tmp_path / "members"
    home.mkdir()
    (home / "auth.json").symlink_to(target)
    found = hermes_api.home_unreadable(home)
    assert len(found) == 1 and found[0][0] == home / "auth.json", found
    assert found[0][1] in (hermes_api.VIRTUAL, "a character device"), found
    os.unlink(home / "auth.json")
    if found[0][1] == hermes_api.VIRTUAL:            # a regular file there; a device is no regular file anywhere
        (home / "skills" / "s" / "references").mkdir(parents=True)
        (home / "skills" / "s" / "references" / "x.md").symlink_to(target)
        assert hermes_api.home_unreadable(home) == []


# ── the second independent review of this round (at 7bf32e34) ──────────────────────────────────────────

@pytest.mark.parametrize("trick", ["a control character", "CR line ends", "plugins/platforms", "a directive"])
def test_yaml_the_look_could_not_read_before_is_still_named_before_any_c_parser_sees_it(world, monkeypatch, trick):
    """The second review: (1) one character YAML calls not printable anywhere in a document made the pure reader
    refuse it whole before its first event, so the look saw nothing, while Hermes' C loader reads on and ends the process
    in the nesting; (2) a SKILL.md with only CR line ends hid its frontmatter from the look, which Hermes finds after
    its universal newlines; (3) Hermes also parses ``plugins/platforms/<name>/plugin.yaml`` of the home, which the look
    did not list; and a document the pure parser cannot read at all is bounded by what can open a collection. Each is
    named now, and no C parser sees it. Red before: no finding, or the simulated C parser ended the test."""
    _c_loader(monkeypatch)
    home = world.home("members")
    deep = "[" * 50_000 + "]" * 50_000
    if trick == "a control character":
        path, text = home / "config.yaml", (home / "config.yaml").read_text(encoding="utf-8") + f"x: {deep}\n# \x01\n"
    elif trick == "CR line ends":
        path, text = home / "skills" / "notes" / "SKILL.md", f"---\rname: notes\rx: {deep}\r---\rbody\r"
    elif trick == "plugins/platforms":
        path, text = home / "plugins" / "platforms" / "xmpp" / "plugin.yaml", f"name: xmpp\nkind: platform\nx: {deep}\n"
    else:
        path, text = home / "config.yaml", f"%YAML 1.3\n---\nx: {deep}\n"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(text.encode("utf-8"))
    result = _in_time(lambda: manage.check_member_profile("members", world.root))
    assert result.problems == (restricted._blocked_text(path, hermes_api.TOO_NESTED, ""),), result.problems


def test_the_timer_hands_hermes_reader_no_config_it_would_not_end_on(world, monkeypatch):
    """The second review (4): the withdrawal's timer reads a let-in server's member ``config.yaml`` with Hermes' reader,
    whose loader is written in C, every 30 s: a file nested too deep ended the process there (executed on 3.11 with
    Hermes' loader; on 3.14 a stack overflow error). It counts now as a file the timer cannot read; Hermes' reader is
    not run on it."""
    from dsp.managed import withdraw

    _c_loader(monkeypatch)
    read = []
    real = hermes_api.read_config_raw
    monkeypatch.setattr(hermes_api, "read_config_raw", lambda home: (read.append(home), real(home))[1])
    path = world.home("members") / "config.yaml"
    path.write_text(path.read_text(encoding="utf-8") + "x: " + DEEP + "\n", encoding="utf-8")
    why = withdraw.lost_second_line("members", world.root)
    assert why == (f"its config.yaml is beyond what the check reads (nested more than {hermes_api.HOME_YAML_DEPTH} deep): "
                   "it counts as one that cannot be read"), why
    assert read == []


def test_each_guard_against_a_document_the_parser_cannot_read_holds_on_its_own(tmp_path):
    """Two guards of ``_yaml_shape`` stand in for each other (mutants of each survived the tests above): characters
    YAML does not take as printable are read as spaces, so a document 150 deep with one of them is named by its depth
    (below the bound on what can open a collection); and a document the parser refuses at its first character is
    bounded by what can open a collection."""
    home = tmp_path / "members"
    home.mkdir()
    (home / "config.yaml").write_text("x: " + "[" * 150 + "]" * 150 + "\n# \x01\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == [(home / "config.yaml", hermes_api.TOO_NESTED)]
    (home / "config.yaml").write_text("\tx: " + "[" * 2000 + "]" * 2000 + "\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == [(home / "config.yaml", hermes_api.TOO_NESTED)]
    (home / "config.yaml").write_text("\tx: [[1]]\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


# ── #731, point 2: what an apply adds does not push config.yaml over a bound of the look ───────────────────────────

def _values(data) -> int:
    """The values of ``data`` as the look counts them (each mapping, list, key and item)."""
    if isinstance(data, dict):
        return 1 + sum(1 + _values(v) for v in data.values())
    return 1 + sum(map(_values, data)) if isinstance(data, list) else 1


def _just_under(world, monkeypatch, bound: str):
    """An unprepared member profile whose ``config.yaml`` is within every bound of the look and passes ``bound`` with
    what the plugin writes into it."""
    # larger than the plugin's own manifest in the home, which the lowered bounds hold for too
    world.make_profile("members", {"personalities": {f"p{i}": "x" * 40 for i in range(1500)}}, plugin=True)
    home = world.home("members")
    if bound == "size":
        monkeypatch.setattr(hermes_api, "SMALL_FILE_LIMIT", hermes_api.config_path(home).stat().st_size + 40)
    elif bound == "values":
        manifests = sum(_values(yaml.safe_load(path.read_text(encoding="utf-8"))) for path in (home / "plugins").glob("*/plugin.yaml"))
        monkeypatch.setattr(hermes_api, "HOME_VALUES", _values(world.read("members")) + manifests + 2)     # counted together
    else:                                                        # the files of the home Hermes reads whole, together
        total = sum(p.stat().st_size for p in hermes_api.home_paths(home)
                    if p.is_file() and hermes_api.read_whole(home, p))
        monkeypatch.setattr(hermes_api, "HOME_READ_BYTES", total + 40)
    assert hermes_api.home_unreadable(home) == []                # within every bound as it is


@pytest.mark.parametrize("bound, words", [("size", "is larger than"), ("values", "values once its YAML aliases"),
                                          ("together", "is where the files Hermes reads whole pass")])
def test_an_apply_does_not_push_a_member_config_over_a_bound_of_the_look(world, monkeypatch, bound, words):
    """#731, point 2: the look read the file on disk, the check the prepared data. A file just under a bound that the
    plugin's own entries push over it passed the check of the prepared profile, ``plan`` and the apply's own check, was
    written, and the profile then failed every check (and the withdrawal's timer took its members out) until someone cut
    the file down. Each door now looks at the file as it would be written and says so, nothing is written there, and the
    run goes on. Red on 4.2.6: the profile could be chosen, and the file written was beyond the bound."""
    from dsp.managed.apply import Refused

    _just_under(world, monkeypatch, bound)
    path = world.home("members") / "config.yaml"
    before = path.read_bytes()
    prepared = manage.check_member_profile("members", world.root, prepared=True)
    assert not prepared.ok and "with the plugin's entries written into it" in prepared.problems[0] \
        and words in prepared.problems[0], prepared.problems
    with pytest.raises(Refused, match="cannot be a member profile"):
        manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    # a profile the store names already (chosen before it grew): plan and apply
    monkeypatch.setattr(manage, "require_member_profile", lambda *args, **kwargs: None)
    report = manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    for shown in (report, manage.reconcile(BOT, root=world.root, dry_run=True)):
        assert any("with the plugin's entries written into it" in p and "nothing written there" in p
                   for p in shown.problems), shown.problems
        assert not shown.checks["members"].ok
    assert path.read_bytes() == before and "members" not in world.writes, "the file was written"
    assert hermes_api.home_unreadable(world.home("members")) == [] and ROLE not in roles(world)


def test_a_prepared_file_far_from_every_bound_is_not_laid_out_in_a_copy(world, monkeypatch):
    """The copy Hermes' writer lays out (it holds what the file holds, credentials too) is made only near a bound."""
    world.make_profile("members", {"personalities": {"p": "x" * 4000}}, plugin=True)
    laid_out = []
    monkeypatch.setattr(hermes_api, "config_as_written", lambda home, document: laid_out.append(home))
    assert manage.check_member_profile("members", world.root, prepared=True).ok and laid_out == []


def test_a_copy_a_killed_process_left_is_removed_by_the_next_layout(tmp_path, monkeypatch):
    """The copy near a bound holds what the member profile's ``config.yaml`` holds, credentials too: one a process left
    that was killed while it laid the file out goes with the next layout, a fresh one (another process at work) stays.
    Hermes' writer is stood in."""
    import types

    writer = types.ModuleType("hermes_cli.config")
    writer.atomic_config_replace = lambda path, document: path.write_text(repr(document), encoding="utf-8")
    monkeypatch.setitem(sys.modules, "hermes_cli", types.ModuleType("hermes_cli"))
    monkeypatch.setitem(sys.modules, "hermes_cli.config", writer)
    monkeypatch.setattr(hermes_api, "default_root", lambda: tmp_path)
    monkeypatch.setattr(hermes_api, "home_override", lambda home: __import__("contextlib").nullcontext())
    base = hermes_api.plugin_data_dir()
    for name, age in (("as-written-old", 3600), ("as-written-new", 0)):
        (base / name).mkdir()
        (base / name / "config.yaml").write_text("secret: x\n", encoding="utf-8")
        os.utime(base / name, (time.time() - age, time.time() - age))
    home = tmp_path / "members"
    home.mkdir()
    (home / "config.yaml").write_text("a: 1\n", encoding="utf-8")
    assert hermes_api.config_as_written(home, {"b": 2}) == b"{'b': 2}"
    assert sorted(p.name for p in base.glob("as-written-*")) == ["as-written-new"]
    assert (home / "config.yaml").read_text(encoding="utf-8") == "a: 1\n"
