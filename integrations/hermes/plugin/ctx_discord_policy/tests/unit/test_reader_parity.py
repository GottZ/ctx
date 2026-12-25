"""4.2.5: the look at a member profile's home sees each file as Hermes' readers see it, or refuses it (#731 point 1,
as a class), and an apply repairs a member profile whose Discord row names a toolset that left Hermes' core (#730).

#731: a YAML document the look's parser could not read and Hermes' loader could carried aliases past the look (a tab
after a key's colon: ruamel's pure parser stops there, its C parser reads on, and ``hermes_yaml.safe_load`` loads with
the C parser first). The class is every way two readers of one file differ: the parser (Hermes' loader takes the C
parser's events, and the pure parser's where C refuses), the bytes made text (byte order marks, which Hermes' readers
do not drop alike), the copy the check compares (two keys that read as one), and the ``.env`` (two tokenizers on Hermes
0.23.2). No Hermes needed: PyYAML's C parser (libyaml) and its pure one stand in for ruamel's, and differ on the same
tab; ``tests/contract/test_reader_parity.py`` repeats each case against Hermes' own readers.
"""

from __future__ import annotations

import os
import sys
import types

import pytest
from fakes.managed_world import member_profile_config
from unit.test_manage import BOT, GUILD, OP, ROLE, roles, world  # noqa: F401  (fixture)

from dsp import hermes_api, manage
from dsp.managed import restricted

TWO_MARKS = "\ufeff\ufeff"


def _tab_bomb(levels: int = 8, fan: int = 10) -> str:
    """The issue's document: a tab after the first key's colon, then aliases ten wide over ``levels`` levels (10**8
    values expanded). The pure parser stops at the tab; the C parser reads it all."""
    lines = ["a0:\t&a0 [" + ", ".join(["x"] * fan) + "]"]
    lines += [f"a{i}: &a{i} [" + ", ".join([f"*a{i - 1}"] * fan) + "]" for i in range(1, levels)]
    return "\n".join(lines) + "\n"


def _place(home, where: str, yaml_text: str):
    """``yaml_text`` as the YAML of ``where`` in ``home`` (a file's whole text, a manifest, or a skill's frontmatter);
    the path."""
    if where == "config.yaml":
        path, text = home / "config.yaml", yaml_text
    elif where == "manifest":
        path, text = home / "plugins" / "other" / "plugin.yaml", yaml_text
    else:
        path, text = home / "skills" / "notes" / where, "---\n" + yaml_text + "---\nbody\n"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    return path


def test_both_parsers_of_hermes_loader_stand_in_here():
    """The unit suite's stand-ins differ where ruamel's parsers do: the C parser reads the tab, the pure one stops."""
    yaml = pytest.importorskip("yaml")
    if not getattr(yaml, "CSafeLoader", None):
        pytest.skip("PyYAML without libyaml")
    parsers = dict(hermes_api._yaml_parsers())
    assert sorted(parsers) == ["C", "pure"]
    assert sum(1 for _ in parsers["C"](_tab_bomb())) > 100
    with pytest.raises(Exception):
        list(parsers["pure"](_tab_bomb()))


@pytest.mark.parametrize("where", ["config.yaml", "manifest", "SKILL.md", "DESCRIPTION.md"])
def test_aliases_only_the_c_parser_reads_are_counted(world, monkeypatch, where):
    """#731 point 1 (the review bot at 398d4d50, executed on Hermes main): the tab after ``a0:`` stopped the look's
    parser, its fallback counted 160 brackets, and the check passed what Hermes' loader expands to 10**8 values. The
    look now counts the events of both parsers Hermes' loader loads with. Red on 4.2.4: no finding."""
    if not getattr(pytest.importorskip("yaml"), "CSafeLoader", None):
        pytest.skip("PyYAML without libyaml")
    asked = []
    monkeypatch.setattr(hermes_api, "skill_names", lambda *a, **k: asked.append("skills"))
    path = _place(world.home("members"), where, _tab_bomb())
    assert hermes_api.home_unreadable(world.home("members")) == [(path, hermes_api.TOO_MANY_VALUES)]
    result = restricted.check("members", world.root)
    assert result.problems == (restricted._blocked_text(path, hermes_api.TOO_MANY_VALUES, ""),), result.problems
    assert asked == []


def test_a_document_only_the_c_parser_reads_is_bounded_in_depth_by_its_events():
    """The C parser's events are counted to the depth bound: 150 levels after a tab are a finding (4.2.4 counted the
    brackets of a text its parser stopped on, more than 1 000 only), 100 pass."""
    if not getattr(pytest.importorskip("yaml"), "CSafeLoader", None):
        pytest.skip("PyYAML without libyaml")
    assert hermes_api._yaml_shape("a:\tb\nx: " + "[" * 150 + "]" * 150 + "\n") == hermes_api.TOO_NESTED
    assert hermes_api._yaml_shape("a:\tb\nx: " + "[" * 99 + "]" * 99 + "\n") is None


def test_each_parser_is_counted_on_its_own(monkeypatch):
    """A finding of either parser is the look's finding, also where the other reads the text within the bounds or
    stops: the C parser first, then the pure one (mutants that counted only the first parser to read the text, or
    stopped at the first that stopped, survive no case here)."""
    small, big = "a: [x]\n", _tab_bomb().replace(":\t", ": ")
    for first, second in ((small, big), (big, small), ("\t[", big), (big, "\t[")):
        def parsers(first=first, second=second):
            import yaml

            def parse(text):
                return yaml.parse(text, Loader=yaml.SafeLoader)
            return [("C", lambda _t: parse(first)), ("pure", lambda _t: parse(second))]
        monkeypatch.setattr(hermes_api, "_yaml_parsers", parsers)
        assert hermes_api._yaml_shape("whatever") == hermes_api.TOO_MANY_VALUES, (first[:10], second[:10])


@pytest.mark.parametrize("where", ["config.yaml", "manifest", "SKILL.md"])
def test_a_yaml_file_that_starts_with_two_byte_order_marks_is_read_two_ways_by_hermes(world, where):
    """Hermes' readers do not drop the same byte order marks: ``read_config_doc`` read a config.yaml that starts with
    two as ``platform_toolsets``, ``read_config_doc_readonly`` (the routed scope's ``secrets:``, the gateway's
    readiness) as ``\\ufeffplatform_toolsets``; the frontmatter reader drops two where the look dropped one, so a
    SKILL.md with two hid its frontmatter, aliases and all, from 4.2.4's look (executed on main). Such a file is a
    finding of its own; one mark reads alike everywhere. Red on 4.2.4: no finding."""
    home = world.home("members")
    yaml_text = "name: notes\na0: &a0 [x, x, x, x, x, x, x, x, x, x]\n" + "".join(
        f"a{i}: &a{i} [" + ", ".join([f"*a{i - 1}"] * 10) + "]\n" for i in range(1, 8))
    path = _place(home, where, yaml_text if where == "SKILL.md" else "name: notes\n")
    text = path.read_bytes()
    path.write_bytes(TWO_MARKS.encode("utf-8") + text)
    found = hermes_api.home_unreadable(home)
    assert found and found[0][0] == path, found
    assert found == [(path, hermes_api.TWO_WAYS)]
    assert "starts with more than one byte order mark" in restricted._blocked_text(path, hermes_api.TWO_WAYS, "")
    path.write_bytes("\ufeff".encode("utf-8") + text)
    expected = [(path, hermes_api.TOO_MANY_VALUES)] if where == "SKILL.md" else []
    assert hermes_api.home_unreadable(home) == expected


def test_the_readers_of_hermes_text_read_two_marks_as_nothing_and_one_as_hermes_does(tmp_path):
    """``read_yaml_cached`` (the runtime hook, the copy of the plugin in a member profile, the manifests of its default
    plugins) and ``yaml_mapping`` read the text Hermes' readers parse: one byte order mark dropped, universal newlines;
    a file with two is read as nothing (each caller fails closed). 4.2.4's ``read_yaml_cached`` kept the mark."""
    path = tmp_path / "plugin.yaml"
    path.write_bytes(b"\xef\xbb\xbfname: other\r\nkind: platform\r")
    assert hermes_api.read_yaml_cached(path) == {"name": "other", "kind": "platform"}
    assert hermes_api.yaml_mapping(path.read_bytes()) == {"name": "other", "kind": "platform"}
    path.write_bytes(b"\xef\xbb\xbf\xef\xbb\xbfname: other\n")
    assert hermes_api.read_yaml_cached(path) is None
    assert hermes_api.yaml_mapping(path.read_bytes()) is None


def test_the_names_of_skill_bundles_are_read_as_hermes_reads_them_and_never_crash_its_loader(world, monkeypatch):
    """``bundle_names`` (the runtime hook reads it for a member's slash command) read a bundle with Hermes' loader
    without the look: a bundle nested 50 000 deep reached the loader that ends the process on Python 3.11 to 3.13, and
    a bundle Hermes' reader reads two ways was read one way. Both now leave the names unknown (the caller fails
    closed). Red on 4.2.4: the simulated C parser ended the test."""
    from unit.test_member_home_bounds import DEEP, _c_loader

    _c_loader(monkeypatch)
    folder = world.home("members") / "skill-bundles"
    folder.mkdir()
    (folder / "ok.yaml").write_text("name: tidy\n", encoding="utf-8")
    assert hermes_api.bundle_names(world.home("members")) == {"ok", "tidy"}
    (folder / "deep.yaml").write_text("name: deep\nx: " + DEEP + "\n", encoding="utf-8")
    assert hermes_api.bundle_names(world.home("members")) is None
    (folder / "deep.yaml").write_bytes(b"\xef\xbb\xbf\xef\xbb\xbfname: two\n")
    assert hermes_api.bundle_names(world.home("members")) is None


@pytest.mark.parametrize("keys", [("1", 1), (True, "True"), (None, "None")])
def test_two_keys_hermes_keeps_apart_are_no_plain_copy(keys):
    """``to_plain`` makes every key text: ``1`` and ``"1"`` of one mapping were one key of the copy, the check saw one
    of the two values and Hermes both. Such a copy is refused (``read_config_plain`` answers None, the check fails).
    Red on 4.2.4: the later value replaced the earlier."""
    first, second = keys
    with pytest.raises(ValueError, match="two keys of one mapping"):
        hermes_api.to_plain({"discord": {first: "a", second: "b"}})
    assert hermes_api.to_plain({"discord": {first: "a"}}) == {"discord": {str(first): "a"}}
    # the plugin's comparison of what it wrote with what reads back (the default profile's file, its settings) takes
    # such a file as it took it before, so a removal is still written there
    assert hermes_api.to_plain({"discord": {first: "a", second: "b"}}, distinct=False) == {"discord": {str(first): "b"}}


def _loader(monkeypatch, assignments):
    """Hermes' loader of a process's environment (``hermes_cli.env_loader._parse_dotenv_file``) reading
    ``assignments``, where the secret scope's reader reads the file as the unit world's reader does."""
    module = types.ModuleType("hermes_cli.env_loader")
    module._parse_dotenv_file = lambda path: list(assignments)
    package = types.ModuleType("hermes_cli")
    package.__path__ = []
    monkeypatch.setitem(sys.modules, "hermes_cli", sys.modules.get("hermes_cli") or package)
    monkeypatch.setitem(sys.modules, "hermes_cli.env_loader", module)


def test_a_name_only_the_loader_of_the_process_environment_reads_is_a_finding(world, monkeypatch):
    """Hermes 0.23.2 reads a profile's ``.env`` with two tokenizers (executed): the secret scope's reads
    ``'DISCORD_BOT_TOKEN'=x`` as the name ``'DISCORD_BOT_TOKEN'`` (quotes and all), python-dotenv, which publishes the
    process environment of a Hermes run in the profile, as ``DISCORD_BOT_TOKEN``. An operator's entry for the odd
    name let 4.2.4's check pass the platform's credential. The check now takes the findings of both readings. Red on
    4.2.4: no finding."""
    home = world.home("members")
    (home / ".env").write_text("'DISCORD_BOT_TOKEN'=x\n", encoding="utf-8")
    _loader(monkeypatch, [("DISCORD_BOT_TOKEN", "x")])
    found = restricted.env_check(home, unlocked=("env:'DISCORD_BOT_TOKEN'",))
    assert [f.path for f in found] == ["env:DISCORD_BOT_TOKEN"], found
    assert found[0].kind == "locked" and "Hermes would run a bot of its own for it" in found[0].text, found
    _loader(monkeypatch, [("'DISCORD_BOT_TOKEN'", "x")])                 # both read it alike
    assert restricted.env_check(home, unlocked=("env:'DISCORD_BOT_TOKEN'",)) == ()


def test_a_loader_that_cannot_read_the_env_fails_the_check(world, monkeypatch):
    """Where Hermes' loader of the process environment is there and fails, what it publishes cannot be known."""
    home = world.home("members")
    (home / ".env").write_text("OPENROUTER_API_KEY=x\n", encoding="utf-8")
    module = types.ModuleType("hermes_cli.env_loader")

    def fails(path):
        raise UnicodeError("no")
    module._parse_dotenv_file = fails
    monkeypatch.setitem(sys.modules, "hermes_cli", types.ModuleType("hermes_cli"))
    monkeypatch.setitem(sys.modules, "hermes_cli.env_loader", module)
    assert [f.text for f in restricted.env_check(home)] == [
        "its .env cannot be read: what it sets for members' turns cannot be known"]


# ── #730: apply writes the member profiles first, asks Hermes again, then admits ─────────────────────────────

def _spotify_on_disk(monkeypatch):
    """Hermes' left-core reading as it reads a home on disk: Spotify is in use where the profile's own Discord row
    names ``spotify`` (``feature_in_use``; executed on 1.0.5: Hermes installs the plugin at its next start)."""
    def installs(home):
        config = hermes_api.read_config_plain(home) or {}
        row = (config.get("platform_toolsets") or {}).get("discord") or []
        return [("spotify", "Spotify")] if "spotify" in row else []
    monkeypatch.setattr(hermes_api, "left_core_installs", installs)


def _row(world) -> list:
    return list((world.read("members").get("platform_toolsets") or {}).get("discord") or [])


def test_an_apply_repairs_the_discord_row_of_a_new_server_and_lets_it_in(world, monkeypatch):
    """#730: a member profile whose Discord row on disk is ``[spotify]`` failed its check, and the first apply refused
    before it wrote anything, so the operator had to take the name out by hand. The apply now writes the member profile
    first (the plugin's own list replaces the row), asks again about the home on disk, and lets the server in after
    the restart. Red on 4.2.4: the row stayed, the server stayed out."""
    _spotify_on_disk(monkeypatch)
    world.make_profile("members", member_profile_config(platform_toolsets={"discord": ["spotify"]}))
    assert _row(world) == ["spotify"] and not restricted.check("members", world.root).ok
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    assert _row(world) != ["spotify"] and "spotify" not in _row(world), _row(world)
    assert restricted.check("members", world.root).ok
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert ROLE in roles(world)


def test_an_apply_keeps_a_server_let_in_when_its_member_profile_is_repaired_by_the_write(world, monkeypatch):
    """#730, the case the issue names: a server let in before, whose member profile's Discord row is set to
    ``[spotify]`` meanwhile (by hand, or by Hermes' own installer). The second check sits between the write of the
    member profile and the write of the default profile: the server stays in, the row is the plugin's again. Red on
    4.2.4: the apply took the server's members out and left the row."""
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert ROLE in roles(world)
    _spotify_on_disk(monkeypatch)
    config = world.read("members")
    config["platform_toolsets"]["discord"] = ["spotify"]
    world.write("members", config)
    assert not restricted.check("members", world.root).ok
    report = manage.reconcile(BOT, root=world.root)
    assert "spotify" not in _row(world), _row(world)
    assert ROLE in roles(world), report.pending
    assert "members" in report.written and report.checks["members"].ok


def test_a_member_profile_whose_write_fails_fails_its_check_and_the_run_still_takes_members_out(world, monkeypatch):
    """A member profile is written before anything is decided: where that write fails, its servers are not let in,
    and the run goes on, so the default profile's file takes their members out."""
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert ROLE in roles(world)
    config = world.read("members")
    config["platform_toolsets"]["discord"] = ["spotify"]          # something the apply writes back
    world.write("members", config)
    real = hermes_api.write_config_raw

    def write(home, document):
        if home == world.home("members"):
            raise hermes_api.ConfigNotWritable(f"{home}/config.yaml: disk full")
        return real(home, document)
    monkeypatch.setattr(hermes_api, "write_config_raw", write)
    from dsp.managed import ledger

    def record():
        return (ledger.load(hermes_api.plugin_data_dir(world.root)).get("files") or {}).get("members")
    before = record()
    # a skill the run would disable there: its write would add a claim to the plugin's record of the file
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: frozenset({"fresh-skill"}))
    report = manage.reconcile(BOT, root=world.root)
    assert ROLE not in roles(world)
    assert not report.checks["members"].ok
    assert any("was not written as planned" in p and "disk full" in p for p in report.problems), report.problems
    assert record() == before                 # the ledger claims nothing the run did not write there


def test_a_dry_run_writes_no_member_profile_and_counts_the_row_as_the_apply_writes_it(world, monkeypatch):
    """``plan`` and the preview of ``/policy`` (a dry run) write nothing, and judge the member profile as the apply's
    check of the written file will: the plugin's Discord row in place of ``[spotify]`` (the independent review of
    4.2.5: the preview refused what the apply repairs, so ``/policy`` could not reach the repair). ``check-profile``
    names the row on disk until an apply has written it."""
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    _spotify_on_disk(monkeypatch)
    config = world.read("members")
    config["platform_toolsets"]["discord"] = ["spotify"]
    world.write("members", config)
    report = manage.reconcile(BOT, root=world.root, dry_run=True)
    assert _row(world) == ["spotify"]
    assert report.checks["members"].ok, report.checks["members"].problems
    problems = restricted.check("members", world.root).problems
    assert any("apply writes the plugin's own list there first and asks Hermes again" in p for p in problems), problems


def test_a_feature_selected_beside_the_row_keeps_the_server_out_after_the_write(world, monkeypatch):
    """Where Hermes counts the profile as using the feature for another reason too (a Spotify login in its
    ``auth.json``), the check of the written file still names it: the apply writes the row and lets nobody in."""
    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    assert ROLE in roles(world)
    home = world.home("members")
    (home / "auth.json").write_text('{"spotify": {"token": "x"}}', encoding="utf-8")

    def installs(home_):
        config = hermes_api.read_config_plain(home_) or {}
        row = (config.get("platform_toolsets") or {}).get("discord") or []
        return [("spotify", "Spotify")] if "spotify" in row or (home_ / "auth.json").is_file() else []
    monkeypatch.setattr(hermes_api, "left_core_installs", installs)
    config = world.read("members")
    config["platform_toolsets"]["discord"] = ["spotify"]
    world.write("members", config)
    report = manage.reconcile(BOT, root=world.root)
    assert "spotify" not in _row(world)
    assert ROLE not in roles(world) and not report.checks["members"].ok


def test_a_member_profile_written_that_does_not_read_back_keeps_its_claim(world, monkeypatch):
    """A file replaced that does not read back as written fails its profile, and the ledger keeps what the write
    added (the independent review of 4.2.5: dropping it made the plugin's entries foreign ones it never takes out)."""
    from dsp.managed import examine, ledger

    manage.activate(BOT, GUILD, by=OP, member_role=ROLE, members_profile="members", root=world.root)
    world.restart()
    manage.finish(BOT, GUILD, by=OP, root=world.root)
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: frozenset({"fresh-skill"}))
    real = examine.verify
    monkeypatch.setattr(examine, "verify", lambda doc, wish: (["changed meanwhile"] if wish.profile == "members"
                                                                 else real(doc, wish)))
    report = manage.reconcile(BOT, root=world.root)
    assert not report.checks["members"].ok and ROLE not in roles(world)
    assert "fresh-skill" in (world.read("members").get("skills") or {}).get("disabled", [])      # written
    record = (ledger.load(hermes_api.plugin_data_dir(world.root)).get("files") or {}).get("members") or {}
    assert "fresh-skill" in str(record.get("lists")), record                                     # still claimed


def test_two_keys_that_read_as_one_in_the_default_profile_do_not_lock_the_operators_out(world):
    """The independent review of 4.2.5: the plain copy refused such a file for every reader, also the default
    profile's own (its operators read as none, every server's members taken out, with a misleading reason). Only the
    member-profile check refuses it; the default profile's readers take it as before."""
    config = world.read("default")
    config.setdefault("discord", {})["channel_prompts"] = {1: "a", "1": "b"}
    world.write("default", config)
    assert (hermes_api.plugin_settings(world.root) or {}).get("operators") == [OP]
    assert hermes_api.read_config_plain(world.root, distinct=False) is not None


# ── the fremd review of 4.2.5: YAML Hermes reads in every routed turn that the look did not read ─────────────

_BOMB = "a0: &a0 [x, x, x, x, x, x, x, x, x, x]\n" + "".join(
    f"a{i}: &a{i} [" + ", ".join([f"*a{i - 1}"] * 10) + "]\n" for i in range(1, 8))


@pytest.mark.parametrize("where", ["status_phrases.yaml", "status_phrases/extra.yml", "status_phrases.yaml/x.yaml",
                                   "locales/de.yaml", "profile.yaml", "context_length_cache.yaml", "OTHER.YAML",
                                   "skins/default.yaml", "proxy/proxy.yaml"])
def test_yaml_hermes_reads_in_every_routed_turn_is_bounded(world, where):
    """The fremd review of 4.2.5 (executed on main, 1.0.6 and 0.23.2): Hermes resolves the status phrases of every
    routed turn from ``status_phrases.yaml`` and ``status_phrases/`` of the member profile's home
    (``gateway/status_phrases.py``) and expands what it reads; 1 153 bytes of aliases held each turn 97 s, and the check
    passed, since the look read none of it. The look now reads every YAML file at the top of the home and in the
    folders Hermes reads YAML from in a turn (``status_phrases``, ``locales``), as it reads ``config.yaml``. Red on
    4.2.4: no finding."""
    home = world.home("members")
    path = home / where
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(_BOMB, encoding="utf-8")
    assert hermes_api.home_unreadable(home) == [(path, hermes_api.TOO_MANY_VALUES)]
    assert not restricted.check("members", world.root).ok
    path.write_text("thinking: [a, b]\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


def test_a_status_phrase_file_that_is_no_regular_file_is_named(world):
    """Hermes reads a phrase file whole in every turn: a FIFO there would stall it; the look names it."""
    import os

    home = world.home("members")
    os.mkfifo(home / "status_phrases.yaml")
    assert hermes_api.home_unreadable(home) == [(home / "status_phrases.yaml", "a FIFO")]


@pytest.mark.parametrize("key", ["display.status_phrases.path", "display.status_phrases.paths",
                                 "display.generic_status_phrases.path",
                                 "display.platforms.discord.status_phrases.paths"])
def test_status_phrase_files_a_display_section_names_are_locked(key):
    """Such a section may name further YAML files of the home, which Hermes reads in every turn
    (``_merge_phrase_config``): locked, whatever the operator allows; the phrases themselves stay allowed. Red on
    4.2.4: allowed with ``display``."""
    from dsp.managed import allowed

    assert allowed.classify(key) == allowed.LOCKED
    assert allowed.unlock_problem(key) is not None
    assert allowed.classify("display.status_phrases.thinking") == allowed.ALLOWED
    config: dict = {}
    node = config
    parts = key.split(".")
    for part in parts[:-1]:
        node = node.setdefault(part, {})
    node[parts[-1]] = "phrases.yaml"
    assert key in {f.path for f in allowed.findings(config, unlocked=(key,)) if f.kind == allowed.LOCKED}


def test_the_runtime_check_sees_a_status_phrase_file_rewritten_in_place(world, monkeypatch):
    """A check is reused while what it looked at stands: a phrase file rewritten in place is looked at anew
    (4.2.4 did not sign it; the check was reused until its time ran out)."""
    from dsp.managed import checker, seen

    home = world.home("members")
    (home / "status_phrases").mkdir()
    (home / "status_phrases" / "x.yaml").write_text("thinking: [a]\n", encoding="utf-8")
    monkeypatch.setattr(seen, "TICK", 0.0)
    answer = checker.ask([checker.question("members", world.root)])[0]
    assert answer.holds()
    (home / "status_phrases" / "x.yaml").write_text("thinking: [a, b, c]\n", encoding="utf-8")
    assert not answer.holds()


@pytest.mark.parametrize("value, refused", [("default", False), ("mono", False), (None, False), ("", False),
                                            ("../cache/x/b", True), ("/etc/hermes/skin", True), ("a.b", True),
                                            (["x"], True)])
def test_a_skin_is_a_plain_name(value, refused):
    """The fremd review's second round (executed on main, 1.0.6 and 0.23.2): Hermes loads ``display.skin`` from
    ``<home>/skins/<name>.yaml`` at the first tool of a member's turn and expands it; ``../cache/x/b`` made it read
    ``<home>/cache/x/b.yaml``, which the look does not read, and an absolute name reaches any YAML file of the host.
    A skin is a plain name now (the home's ``skins/`` is looked at). Red on 4.2.4: every value allowed."""
    from dsp.managed import allowed

    found = [f for f in allowed.findings({"display": {"skin": value}}) if f.path == "display.skin"]
    assert bool(found) == refused, found
    assert all(f.kind == allowed.LOCKED for f in found)


@pytest.mark.parametrize("spoil", ["large", "fifo", "zero"])
def test_soul_md_hermes_reads_whole_is_bounded(world, spoil):
    """The fremd review's third round (executed on main, 1.0.6 and 0.23.2): Hermes reads ``SOUL.md`` of the member
    profile's home whole when a process first loads the home's configuration (the check's own process included, no
    time limit) and in every routed Discord turn: 64 MiB took a turn's prompt 52 to 84 s, a link to ``/dev/zero`` ended
    the process out of memory, a FIFO held the check. The look names it like every file Hermes reads whole. Red on
    4.2.4: no finding."""
    import os

    home = world.home("members")
    path = home / "SOUL.md"
    if spoil == "large":
        with open(path, "wb") as out:
            out.truncate(hermes_api.SMALL_FILE_LIMIT + 1)
        expected = hermes_api.TOO_LARGE
    elif spoil == "fifo":
        os.mkfifo(path)
        expected = "a FIFO"
    else:
        if not os.path.exists("/dev/zero"):
            pytest.skip("no /dev/zero")
        path.symlink_to("/dev/zero")
        expected = "a character device"
    assert hermes_api.home_unreadable(home) == [(path, expected)]
    os.unlink(path)
    path.write_text("You are helpful.\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == []


def test_names_the_op_env_layer_sets_are_checked_like_those_of_env(world):
    """Hermes reads ``.op.env`` beside ``.env`` (``hermes_cli/env_loader.py``: it fills what ``.env`` leaves unset, in a
    process that runs in the profile and in its secret-source hydration); the check read ``.env`` only, so a platform's
    credential there passed (found by the contract test that records what Hermes reads to prepare a member's turn).
    Red on 4.2.4: no finding."""
    home = world.home("members")
    (home / ".op.env").write_text("DISCORD_BOT_TOKEN=x\n", encoding="utf-8")
    found = restricted.env_check(home)
    assert [(f.path, f.kind) for f in found] == [("env:DISCORD_BOT_TOKEN", "locked")], found
    assert found[0].text.startswith("its .op.env sets DISCORD_BOT_TOKEN"), found
    assert not restricted.check("members", world.root).ok


def test_the_copy_of_config_yaml_hermes_can_load_is_bounded_and_no_other_fails_the_profile(world):
    """Hermes keeps copies of config.yaml under ``backups/config/`` and loads one of them, the newest good one, with its
    YAML loader when the file breaks (``config_backups.load_newest_good_backup``): bounded like config.yaml, whatever its
    suffix (red on 4.2.4: no finding). An older good copy, one made for another reason or beside the file it never loads,
    so what they hold fails no profile, and older ones count toward nothing (#738, point 4; red on 4.2.8: each was a
    finding, with a remedy for a file somebody edits)."""
    home = world.home("members")
    copies = home / "backups" / "config"
    copies.mkdir(parents=True)
    days = (*range(1, 10), 20, *range(10, 20))                                  # the newest neither first nor last in the folder
    for path in (*(copies / f"config.yaml.good.202612{day:02}-101742" for day in days), copies / "config.yaml.corrupt.20261231-000000",
                 copies / "config.yaml.pre-setup.20270101-000000", home / "config.yaml.bak",
                 home / "config.yaml.good.20270101-000000"):
        path.write_text(_BOMB, encoding="utf-8")
    os.mkfifo(copies / "config.yaml.good.20270102-000000")                    # Hermes takes regular files only
    newest = copies / "config.yaml.good.20261220-101742"
    newest.write_text("model: {default: m}\n", encoding="utf-8")
    assert hermes_api.home_unreadable(home) == [] and restricted.check("members", world.root).ok
    newest.write_text(_BOMB, encoding="utf-8")
    assert hermes_api.home_unreadable(home) == [(newest, hermes_api.TOO_MANY_VALUES)]
    text, = restricted.check("members", world.root).problems
    assert text.endswith("remove it (a copy Hermes keeps of config.yaml)"), text


@pytest.mark.parametrize("how", ["large", "a link into /proc"])
@pytest.mark.parametrize("name", ["backups/config/config.yaml.good.20270101-000000",
                                  "backups/config/config.yaml.corrupt.20270101-000000",
                                  "backups/config/config.yaml.pre-setup.20270101-000000", "config.yaml.corrupt.2.bak"])
def test_a_copy_of_config_yaml_hermes_reads_to_compare_is_bounded_too(world, name, how):
    """Before Hermes makes a copy it reads the newest one of the same reason whole (``backup_config``: ``corrupt`` when the
    file does not parse, the check's own reading of it included), and it moves an old copy beside the file there first. The
    independent check of this version: with the good one alone in the look, a 3 GB ``corrupt`` one was read into the
    gateway's process. Each is in the look by kind and size; a member profile's reader and every other one refuse one Hermes
    could not hold."""
    home = world.home("members")
    path = home / name
    path.parent.mkdir(parents=True, exist_ok=True)
    older = path.with_name("config.yaml.corrupt.20250101-000000")
    older.symlink_to("/proc/self/status")                                      # not the newest: Hermes opens it never
    if how == "large":
        with open(path, "wb") as out:                                          # sparse: no disk
            out.truncate(hermes_api.HOME_READ_BYTES + 1)
    elif path.parent == home:
        return                                                                 # Hermes moves no link
    else:
        path.symlink_to("/proc/self/status")
    if "corrupt" not in name or path.parent == home:
        older.unlink()
    assert hermes_api.home_unreadable(home) == [(path, hermes_api.TOO_LARGE if how == "large" else hermes_api.VIRTUAL)]
    with pytest.raises(hermes_api.ConfigNotWritable, match=path.name):
        hermes_api._refuse_what_waits(home)
