"""What a member profile's home holds can fail that profile's check, never stall it or run it without bound (the
review bot on PR #714 at 280af5c4, swept as a class), against Hermes' own code.

Hermes walks ``skills/`` with links followed (``agent/skill_utils.py:iter_skill_index_files``: on 0.23.2 without a guard
against a loop of links, from 1.0.4 on with one against a link to a folder it is in, never against links that fan out),
reads the files of the home whole, and expands YAML aliases when it loads ``config.yaml``. Each red half shows Hermes
held by such a home (in a child process with a time limit, so nothing of it runs on); the check answers at once with the
finding, before Hermes is asked. The unit suite has the plugin's side of every case (``tests/unit/
test_member_home_bounds.py``).
"""

from __future__ import annotations

import os
import shutil
import subprocess
import sys
import threading
import time
from pathlib import Path

import pytest

from contract.test_member_profile import _test_home
from contract.test_without_plugin import _forget_plugin_modules, build_world

_HERMES_READS = {
    # Hermes' skill finder over the home's skills (what the check's skill list asks, and every agent start)
    "skills": "from tools.skills_tool import find_all_skills\nfind_all_skills(skip_disabled=True)\n",
    # Hermes' load of the profile's config.yaml (what a routed turn and the check's resolver read)
    "config": ("import os\nfrom pathlib import Path\nfrom hermes_cli.config_effective import load_user_config_effective\n"
               "load_user_config_effective(Path(os.environ['HERMES_HOME']) / 'config.yaml')\n"),
}


def _hermes_time(hermes, home: Path, what: str, limit: float):
    """Seconds Hermes' own ``what`` (:data:`_HERMES_READS`) takes on a copy of ``home`` as the active home, in a child
    process; None when it has not ended after ``limit`` seconds (it is killed then)."""
    copy = home.parent / f"{home.name}-copy-{what}-{time.monotonic_ns()}"
    shutil.copytree(home, copy, symlinks=True)
    env = {**os.environ, "HERMES_HOME": str(copy), "PYTHONPATH": str(hermes.src)}
    started = time.monotonic()
    try:
        subprocess.run([sys.executable, "-c", _HERMES_READS[what]], env=env, timeout=limit, capture_output=True,
                       check=False)
    except subprocess.TimeoutExpired:
        return None
    finally:
        shutil.rmtree(copy, ignore_errors=True)
    return time.monotonic() - started


def _check_in_time(w, limit=60.0):
    from dsp.managed import restricted

    box: dict = {}
    thread = threading.Thread(target=lambda: box.update(value=restricted.check("members", w.root)), daemon=True)
    started = time.monotonic()
    thread.start()
    thread.join(limit)
    took = time.monotonic() - started
    _forget_plugin_modules()
    assert not thread.is_alive(), f"the check did not answer within {limit} s"
    return box["value"], took


def _fan_out(skills: Path, levels: int = 26) -> None:
    for i in range(levels):
        (skills / f"f{i}").mkdir(parents=True, exist_ok=True)
    for i in range(levels - 1):
        for name in ("l1", "l2"):
            (skills / f"f{i}" / name).symlink_to(skills / f"f{i + 1}", target_is_directory=True)
    (skills / f"f{levels - 1}" / "SKILL.md").write_text("---\nname: deep\ndescription: d\n---\n", encoding="utf-8")


def _loops(skills: Path) -> None:
    (skills / "a").mkdir(parents=True, exist_ok=True)
    for name in ("up1", "up2"):
        (skills / "a" / name).symlink_to(skills, target_is_directory=True)


def _bomb(levels: int = 7, fan: int = 10) -> str:
    lines = ["model:", "  default: test-model", "a0: &a0 [x, x, x, x, x, x, x, x, x, x]"]
    lines += [f"a{i}: &a{i} [" + ", ".join([f"*a{i - 1}"] * fan) + "]" for i in range(1, levels)]
    return "\n".join(lines) + "\n"


@pytest.mark.parametrize("case", ["links that fan out", "two loops of links"])
def test_red_links_under_skills_hold_hermes_skill_finder_and_the_check_names_them_at_once(hermes, tmp_path,
                                                                                       monkeypatch, case):
    """Links under ``skills/`` that fan out (each folder links twice to the next: 2**25 paths) hold Hermes' skill
    finder on every release; two links to the folder they are in hold it on 0.23.2 (no guard against loops). The check
    counts each path a link makes and stops at its bound, or names the loop: it answers at once, and Hermes is not
    asked. Red before (280af5c4): the check looked at each real folder once, passed, and asked Hermes' finder, which
    then held the check."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = w.root / "profiles" / "members"
    baseline = _hermes_time(hermes, home, "skills", 120)
    assert baseline is not None
    (_fan_out if case == "links that fan out" else _loops)(home / "skills")
    held = _hermes_time(hermes, home, "skills", baseline + 20) is None
    hermes.write_report(f"skills-links-{case.replace(' ', '-')}", {"hermes_held": held, "baseline_s": baseline})
    if case == "links that fan out":
        assert held, "Hermes' skill finder did not take long on links that fan out: this case shows nothing"   # the gap
    result, took = _check_in_time(w)
    words = "holds more entries than the check looks at" if case == "links that fan out" else "is a link to a folder it is in"
    assert len(result.problems) == 1 and words in result.problems[0], result.problems
    assert took < 30, took


def test_red_a_config_whose_aliases_expand_without_end_holds_hermes_load_and_the_check_names_it_at_once(
        hermes, tmp_path, monkeypatch):
    """About 400 bytes of YAML aliases are 10 million values: Hermes' load of the member profile's ``config.yaml``
    expands them (8.4 s on main, ten times that per level more); the check counts what they expand to without expanding
    them, and answers at once. Red before: the check copied the expansion (``to_plain``) and asked Hermes' load, and
    both grew without bound with the levels."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = w.root / "profiles" / "members"
    baseline = _hermes_time(hermes, home, "config", 120)
    assert baseline is not None
    text = (home / "config.yaml").read_text(encoding="utf-8") + _bomb()[len("model:\n  default: test-model\n"):]
    (home / "config.yaml").write_text(text, encoding="utf-8")
    took = _hermes_time(hermes, home, "config", baseline + 120)
    held = took is None or took > 2 * baseline + 3
    hermes.write_report("config-alias-bomb", {"hermes_s": took, "baseline_s": baseline})
    assert held, f"Hermes' load took {took} s on the aliases, {baseline} s without: this case shows nothing"  # the gap
    result, took = _check_in_time(w)
    assert len(result.problems) == 1 and "holds more than 100000 values once its YAML aliases are expanded" \
        in result.problems[0], result.problems
    assert took < 30, took


def test_a_deep_skills_tree_fails_the_check_in_time(hermes, tmp_path, monkeypatch):
    """A ``skills/`` tree 1 200 folders deep: the check names it without walking it to the end (``os.walk`` recursed
    on Python 3.11 and raised RecursionError; the look at each real folder once was quadratic in its depth)."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    path = str(w.root / "profiles" / "members" / "skills")
    os.makedirs(path, exist_ok=True)
    for _ in range(1200):                # os.makedirs recurses itself
        path = os.path.join(path, "d")
        os.mkdir(path)
    result, took = _check_in_time(w)
    assert len(result.problems) == 1 and "folders more than 32 deep" in result.problems[0], result.problems
    assert took < 30, took


def test_every_file_hermes_opens_in_the_whole_check_is_one_the_check_bounds_in_size(hermes, tmp_path, monkeypatch):
    """Every file of the member profile's home Hermes opens while the whole check runs (an audit hook, in a home that
    has each file Hermes reads, a skill among them) is one the check bounds in size before it asks Hermes
    (``hermes_api.read_whole``): Hermes reads them whole. ``auth.lock`` is opened and never read. A file a later Hermes
    reads in addition, that the bound does not name, fails this."""
    from dsp import hermes_api
    from dsp.managed import restricted

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = w.root / "profiles" / "members"
    for name, text in ((".env", "HASS_TOKEN=\nXAI_API_KEY=\n"), ("auth.json", "{}"), ("gateway.json", "{}"),
                       ("cron/jobs.json", '{"jobs": []}'), ("weixin/accounts/acc.json", "{}"),
                       ("skills/notes/SKILL.md", "---\nname: notes\ndescription: d\n---\nbody\n"),
                       ("skills/notes/references/big.md", "x"), ("skills/notes/DESCRIPTION.md", "d")):
        (home / name).parent.mkdir(parents=True, exist_ok=True)
        (home / name).write_text(text, encoding="utf-8")
    opened: list[str] = []
    recording = [False]

    def hook(event, args):
        if recording[0] and event == "open" and args and isinstance(args[0], (str, bytes, os.PathLike)):
            opened.append(os.fsdecode(args[0]))
    sys.addaudithook(hook)
    recording[0] = True
    try:
        restricted.check("members", w.root)
        restricted.check("members", w.root, prepared=True)
    finally:
        recording[0] = False
        _forget_plugin_modules()
    inside = sorted({str(Path(p).relative_to(home)) for p in opened if Path(p).is_relative_to(home)
                     and Path(p).relative_to(home).parts[0] not in ("backups", "ctx_discord_policy")
                     and Path(p).is_file()})
    # auth.lock and the locks the look asks (hermes_api.LOCKED_FILES) are opened and never read
    unbounded = [p for p in inside if p != "auth.lock" and p not in hermes_api.LOCKED_FILES
                 and not hermes_api.read_whole(home, home / p)]
    hermes.write_report("whole-check-read", {"opened": inside, "unbounded": unbounded})
    assert {".env", "auth.json", "skills/notes/SKILL.md"} <= set(inside), inside       # the hook saw Hermes read
    assert not unbounded, unbounded


# ── the independent review of the fourth round (at fdf723d1) ────────────────────────────────────────────

def test_red_a_skill_folder_named_in_the_configuration_holds_hermes_and_the_check_and_apply_answer_at_once(
        hermes, tmp_path, monkeypatch):
    """``skills.external_dirs`` of the member profile (a locked key, a finding of its own) names a folder of the home
    outside ``skills/`` with links that fan out: Hermes' skill finder walks it without end (the review executed it on
    main and 1.0.5), and the check asked it, and so did an apply, whose pause of a server was never written. Now every
    folder Hermes' finder walks for the profile is looked at first: the check names it at once, and an apply that pauses
    the server writes the pause."""
    import time as clock

    from contract.test_member_profile import _edit_member_config
    from contract.test_without_plugin import GUILD, OP
    from dsp.capabilities import Capabilities
    from dsp.managed.apply import apply
    from dsp.managed.desired import Desired, Server
    from dsp.managed.liveness import GatewayStart

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = w.root / "profiles" / "members"
    _fan_out(home / "notes-tree")
    _edit_member_config(w, lambda doc: doc.setdefault("skills", {}).update(external_dirs=["notes-tree"]))
    held = _hermes_time(hermes, home, "skills", 60) is None
    hermes.write_report("skills-external-dirs", {"hermes_held": held})
    assert held, "Hermes' skill finder did not take long on the external folder: this case shows nothing"   # the gap
    result, took = _check_in_time(w)
    assert any("for its skills" in p and "holds more entries than the check looks at" in p for p in result.problems), \
        result.problems
    assert took < 30, took
    before = (w.root / "config.yaml").read_text(encoding="utf-8")
    desired = Desired(operators=(OP,), general_profile="members", caps=Capabilities(),
                      servers=(Server(GUILD, "paused", "members", member_roles=("1",), conversation_channels=()),))
    box: dict = {}
    thread = threading.Thread(target=lambda: box.update(value=apply(
        desired, root=w.root, start=GatewayStart(2, clock.time() - 600, ("default", "members")))), daemon=True)
    thread.start()
    thread.join(60)
    _forget_plugin_modules()
    assert not thread.is_alive(), "the apply did not end within 60 s"
    assert "value" in box
    assert (w.root / "config.yaml").read_text(encoding="utf-8") != before, "the apply wrote nothing"


def test_red_a_skill_frontmatter_whose_aliases_expand_holds_hermes_and_the_check_names_it_at_once(
        hermes, tmp_path, monkeypatch):
    """A ``SKILL.md`` of 514 bytes whose frontmatter lists aliases of a part of 100 million values under ``platforms``:
    Hermes' skill finder writes each platform as text and expands them (the review: 20 s and more on main, 1.0.5 and
    0.23.2, after which the check passed). The check counts the frontmatter's values from the parser's events and
    answers at once; Hermes is not asked."""
    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = w.root / "profiles" / "members"
    baseline = _hermes_time(hermes, home, "skills", 120)
    assert baseline is not None
    lines = ["---", "name: notes", "description: d", "a0: &a0 [x, x, x, x, x, x, x, x, x, x]"]
    lines += [f"a{i}: &a{i} [" + ", ".join([f"*a{i - 1}"] * 10) + "]" for i in range(1, 8)]
    lines += ["platforms: [*a7, *a7]", "---", "body"]
    (home / "skills" / "notes").mkdir(parents=True, exist_ok=True)
    (home / "skills" / "notes" / "SKILL.md").write_text("\n".join(lines) + "\n", encoding="utf-8")
    took_hermes = _hermes_time(hermes, home, "skills", baseline + 120)
    hermes.write_report("skill-frontmatter-aliases", {"hermes_s": took_hermes, "baseline_s": baseline})
    assert took_hermes is None or took_hermes > 2 * baseline + 3, (took_hermes, baseline)          # the gap
    result, took = _check_in_time(w)
    assert len(result.problems) == 1 and "holds more than 100000 values once its YAML aliases are expanded" \
        in result.problems[0], result.problems
    assert took < 30, took


def test_yaml_nested_too_deep_for_hermes_loader_is_named_before_the_loader_sees_it(hermes, tmp_path, monkeypatch):
    """A ``config.yaml`` nested 50 000 deep: Hermes' YAML loader (C) ends the process on Python 3.11 to 3.13 (the
    review executed it; this suite runs on 3.14, where the loader raises instead, recorded). The check names it from a
    parser written in Python that stops at 100 levels, before any loader of Hermes reads the file."""
    from hermes_yaml import safe_load

    _test_home(tmp_path, monkeypatch)
    w = build_world(hermes, tmp_path, monkeypatch)
    home = w.root / "profiles" / "members"
    deep = "x: " + "[" * 50_000 + "]" * 50_000 + "\n"
    (home / "config.yaml").write_text((home / "config.yaml").read_text(encoding="utf-8") + deep, encoding="utf-8")
    try:
        safe_load(deep)
        loader = "parsed"
    except BaseException as exc:          # noqa: BLE001 -- recorded: what Hermes' loader does on this interpreter
        loader = type(exc).__name__
    hermes.write_report("yaml-nested", {"python": sys.version.split()[0], "hermes_loader": loader})
    result, took = _check_in_time(w)
    assert len(result.problems) == 1 and "holds YAML nested more than 100 deep" in result.problems[0], result.problems
    assert took < 30, took


@pytest.mark.parametrize("skills", [20, 480])
def test_red_the_preview_judges_the_file_the_apply_writes_by_the_looks_bounds(hermes, tmp_path, monkeypatch, skills):
    """The class review of 4.2.6 (executed on main): the preview (``check(prepared=True)``: the plan, ``/policy``, the
    choice of a member profile) judged the file on disk by the look and the prepared file only by the allowlist; with
    480 skills the preview passed, the file the apply wrote held 1 037 values (the plugin names each skill twice), and
    the apply's check after the write refused the profile. The preview now says what that check will say, and why; a
    profile of a few skills passes both. Red on 4.2.6 before the class review: the preview passed 480 skills."""
    from dsp import hermes_api
    from dsp.managed import restricted

    w = build_world(hermes, tmp_path, monkeypatch)
    root = Path(w.root)
    member = root / "profiles" / "members"
    for number in range(skills):
        folder = member / "skills" / f"s{number:04d}"
        folder.mkdir(parents=True)
        (folder / "SKILL.md").write_text(f"---\nname: s{number:04d}\ndescription: x\n---\nbody\n", encoding="utf-8")
    try:
        preview = restricted.check("members", root, prepared=True)
        config, changed, why = restricted._as_prepared("members", member)
        assert why is None and changed
        hermes_api.write_config_raw(member, config)                # what the apply writes, through Hermes' writer
        written = restricted.check("members", root)
        assert preview.ok == written.ok, (preview.problems[:2], written.problems[:2])
        if skills == 480:
            assert not preview.ok and "names each of the profile's skills twice" in preview.problems[0], \
                preview.problems[:2]
        else:
            assert preview.ok, preview.problems
    finally:
        _forget_plugin_modules()
