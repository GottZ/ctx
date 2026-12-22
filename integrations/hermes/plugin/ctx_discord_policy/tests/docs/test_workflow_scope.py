"""The plugin's workflows, and what the README and the manifest say about what they test.

Four files of the plugin live outside its directory: the two workflow files and the banner, also in the 2:1 format
of Hermes' plugin catalog. The workflow has to run when any of them changes (a test of the plugin guards the
upstream workflow file), the private-value scan has to cover each of them, and the scan has to run again when a
pull request's text is edited. Where the
README or the manifest describes testing (main does not block, Linux only, when the self-check runs), it says
what the code and the workflows do.
"""

from __future__ import annotations

import shlex
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
PLUGIN_GLOB = "integrations/hermes/plugin/ctx_discord_policy/**"
OUTSIDE = {
    ".github/workflows/hermes-ctx-discord-policy.yml",
    ".github/workflows/hermes-ctx-discord-policy-upstream.yml",
    "integrations/hermes/assets/ctx_discord_policy.webp",
    "integrations/hermes/assets/ctx_discord_policy_card.webp",
}


def _load_yaml(text: str):
    try:
        import yaml  # PyYAML

        return yaml.safe_load(text)
    except ImportError:
        from ruamel.yaml import YAML

        return YAML(typ="safe").load(text)


def _repo() -> Path:
    for base in ROOT.parents:
        if (base / ".github" / "workflows" / "hermes-ctx-discord-policy.yml").is_file():
            return base
    raise AssertionError(f".github/workflows/hermes-ctx-discord-policy.yml not found above {ROOT}")


def _workflow() -> dict:
    data = _load_yaml((_repo() / ".github" / "workflows" / "hermes-ctx-discord-policy.yml").read_text(encoding="utf-8"))
    data["on"] = data.pop("on", None) or data.pop(True)  # YAML 1.1 reads the key `on` as true
    return data


def _commands(run: str) -> list[list[str]]:
    """The commands of a step's ``run`` text as bash reads them, each split into words: a comment is none, a line that
    ends in a backslash goes on in the next. A control operator (``||``, ``;``, ``|``, ``&``) hides the exit status of
    the command before it from the job, so none may stand in the text."""
    commands, begun = [], ""
    for line in run.splitlines():
        if not begun and line.lstrip().startswith("#"):
            continue
        if line.endswith("\\"):
            begun += line[:-1] + " "
            continue
        lexer = shlex.shlex(begun + line, posix=True, punctuation_chars=True)
        lexer.whitespace_split = True
        begun, words = "", list(lexer)
        if words:
            commands.append(words)
    hiding = [words for words in commands if any(set(word) <= set("|&;()") for word in words if word)]
    assert not begun and not hiding, hiding or begun
    return commands


def test_the_outside_files_exist():
    repo = _repo()
    assert all((repo / path).is_file() for path in OUTSIDE), [p for p in OUTSIDE if not (repo / p).is_file()]


def test_the_workflow_runs_for_every_file_of_the_plugin():
    triggers = _workflow()["on"]
    for event in ("push", "pull_request"):
        assert set(triggers[event]["paths"]) == {PLUGIN_GLOB} | OUTSIDE, event
    assert set(triggers["pull_request"]["types"]) == {"opened", "synchronize", "reopened", "edited"}


def test_the_scan_covers_every_file_of_the_plugin():
    steps = _workflow()["jobs"]["scan"]["steps"]
    run = next(step["run"] for step in steps if "ci/private_scan.py" in step.get("run", ""))
    [argv] = _commands(run)
    assert argv[:2] == ["python", "ci/private_scan.py"], argv
    also = {argv[i + 1] for i, arg in enumerate(argv) if arg == "--also"}
    assert also == OUTSIDE, also
    assert "--text-env" in argv and "PR_TEXT" in argv


def _readme() -> str:
    return (ROOT / "README.md").read_text(encoding="utf-8")


def _manifest() -> dict:
    return _load_yaml((ROOT / "plugin.yaml").read_text(encoding="utf-8"))


def test_the_readme_says_main_does_not_block_where_the_workflow_lets_it_pass():
    contract = _workflow()["jobs"]["contract"]
    assert "matrix.ref == 'main'" in str(contract.get("continue-on-error"))
    row = next(line for line in _readme().splitlines() if line.startswith("| `main` |"))
    assert "does not block" in row and "daily run" in row, row


def test_the_contract_job_counts_findings_as_the_daily_run_does():
    """#765: a contract test that skipped on every current Hermes passed the pull request of 4.2.5 and was reported as
    a security finding every night after it. The contract job runs the daily run's own count over its results
    (``ci/compat_report.py``: a skipped contract test is a finding), on every ref but the oldest supported release,
    which the daily run does not test. Its step is the two commands and nothing beside them that could hide how one
    ended (the review of #792: a command commented out, or followed by ``|| true``, went unseen)."""
    workflow = _workflow()
    job = workflow["jobs"]["contract"]
    oldest = "v" + _manifest()["requires_hermes"].removeprefix(">=")
    refs = job["strategy"]["matrix"]["ref"]
    assert oldest in refs and len(refs) > 1, refs
    tests = next(step for step in job["steps"] if step.get("name") == "Contract tests")
    out = tests["env"]["CONTRACT_OUT"].removeprefix("${{ github.workspace }}/")
    assert "--junitxml=$CONTRACT_OUT/compat-$HERMES_REF/junit.xml" in _commands(tests["run"])[-1]
    count = next(step for step in job["steps"] if "ci/compat_report.py" in step.get("run", ""))
    assert count["if"] == f"${{{{ matrix.ref != '{oldest}' }}}}", count["if"]
    assert "continue-on-error" not in count and count["env"]["HERMES_REF"] == "${{ matrix.ref }}"
    assert workflow["defaults"]["run"]["shell"] == "bash" and "shell" not in count    # bash -e: a failure ends the step
    report = "$RUNNER_TEMP/report.json"
    assert _commands(count["run"]) == [
        ["python3", "ci/compat_report.py", "summarize", f"$GITHUB_WORKSPACE/{out}", "--expect", "$HERMES_REF",
         "--out", report],
        ["python3", "ci/compat_report.py", "verdict", report]]
    assert job["steps"].index(tests) < job["steps"].index(count)


def test_the_compatibility_table_names_the_refs_of_every_change_and_calls_no_pinned_one_the_latest():
    """The contract job's refs are pinned in the workflow; which releases are the latest changes without it (v1.0.6
    stood there as the latest release when v1.0.8 was out)."""
    table = _readme().split("## Compatibility", 1)[1].split("\n## ", 1)[0]
    rows = [[cell.strip(" `") for cell in line.split("|")[1:-1]] for line in table.splitlines() if line.startswith("| ")]
    notes = {ref: note for ref, tested, note in rows if "on every change" in tested}
    assert set(notes) == set(_workflow()["jobs"]["contract"]["strategy"]["matrix"]["ref"]), notes
    assert not [ref for ref, note in notes.items() if "latest" in note], notes


def test_platforms_without_a_test_run_are_named_in_the_readme():
    """The manifest lists macOS and Windows; every job of the plugin's workflows runs on Linux."""
    repo = _repo()
    runners = set()
    for name in ("hermes-ctx-discord-policy.yml", "hermes-ctx-discord-policy-upstream.yml"):
        jobs = _load_yaml((repo / ".github" / "workflows" / name).read_text(encoding="utf-8"))["jobs"]
        runners |= {job["runs-on"] for job in jobs.values()}
    assert runners == {"ubuntu-latest"}, runners
    untested = {"macos": "macOS", "windows": "Windows"}
    listed = [untested[p] for p in _manifest()["platforms"] if p in untested]
    limits = _readme().split("## What does not work, or only partly", 1)[1].split("\n## ", 1)[0]
    assert listed and all(name in limits for name in listed), listed


def test_the_protection_claims_say_where_the_protection_is():
    """The boundary is Hermes' configuration: the manifest says so, and the README says what holds without the
    plugin and what goes with it (a claim about checks "at start" or "fail closed while it runs" belongs to 3.x).
    Since 4.1.0 neither claims that all of it holds without the plugin: members' @ references to the member
    profile's cache and @url: only the loaded plugin holds back (tests/contract/test_member_profile.py), and both
    say so where they say what holds."""
    manifest = " ".join(_manifest()["description"].split())
    text = " ".join(_readme().split())
    for claim in (manifest, text):
        assert "the protection holds without the plugin" not in claim
    assert "hold through that configuration without the plugin" in manifest
    assert "@url: only the loaded plugin holds back" in manifest
    intro = " ".join(_readme().split("## How it works", 1)[0].split())
    assert "through Hermes' configuration alone" in intro and "only the loaded plugin holds back" in intro
    section = _readme().split("## Without the plugin", 1)[1].split("\n## ", 1)[0]
    for heading in ("**Holds without the plugin**", "**Holds only while the plugin is loaded**",
                    "**Does not hold, even with the plugin loaded:**"):
        assert heading in section, heading
    assert "## Without the plugin" in _readme()
    for old in ("while it runs, protection fails closed", "when the Discord bot connects, the plugin checks"):
        assert old not in text and old not in manifest
    assert "Under `plugins.isolation: host`" in text and "The configuration the plugin wrote earlier keeps protecting" \
        in text


def test_the_claims_about_separate_member_profiles_name_the_roots_desktop_pastes():
    """Without the plugin, a member of any member profile reaches the ``composer-pastes`` folder of the Hermes root
    (``tests/contract/test_member_profile.py``, the gap test): separate member profiles per server do not close it.
    Every place that says what separate profiles or the loaded plugin keep out names it."""
    readme = " ".join(_readme().split())
    separate = readme.split("Separate member profiles per server", 1)[1].split("How the loaded plugin", 1)[0]
    assert "`composer-pastes`" in separate and "every member profile" in separate, separate
    safety = readme.split("## Safety in short", 1)[1].split("- **Authority lives on the host.**", 1)[0]
    assert "`composer-pastes`" in safety and "either way" in safety, safety
    intro = readme.split("## How it works", 1)[0]
    assert "`composer-pastes`" in intro
    manifest = " ".join(_manifest()["description"].split())
    assert "Desktop pastes of the Hermes root" in manifest


def test_the_per_server_limit_holds_only_for_a_member_profile_that_is_not_the_general_one():
    """A server's member profile may be the general member profile (``activate`` makes the first server's the general
    one when none is set, and no setter refuses the same name for both: ``tests/unit/test_profile_choice.py`` lets
    servers in that way). The catch-all route takes everyone the bot admits without a server route of their own into
    the general member profile, so such a server's members share their attachments with all of them, and without the
    plugin those reach them. Every place that states the limit per server says so."""
    readme = " ".join(_readme().split())
    separate = readme.split("Separate member profiles per server", 1)[1].split("How the loaded plugin", 1)[0]
    assert "not the general member profile" in separate and "catch-all route" in separate, separate
    assert "`activate`" in separate, separate
    safety = readme.split("## Safety in short", 1)[1].split("- **Authority lives on the host.**", 1)[0]
    assert "other than the general member profile" in safety and "catch-all route" in safety, safety
    manifest = " ".join(_manifest()["description"].split())
    assert "per server" not in manifest.replace("a member role per server", ""), manifest


def test_a_failing_former_profile_keeps_members_out_only_while_it_fails():
    """An Apply checks the profiles the running gateway still routes members to on every run
    (``dsp/managed/apply.py``): a former profile that fails keeps the server's members out while it fails, until the
    gateway restarts or a later Apply finds it passing, and the other conditions for letting members in still apply.
    The README and the changelog say so, and promise no admission before the restart."""
    readme = " ".join(_readme().split())
    changelog = " ".join((ROOT / "CHANGELOG.md").read_text(encoding="utf-8").split())
    for name, text in (("README", readme), ("CHANGELOG", changelog)):
        assert "keeps the server's members out of Hermes' allowlist until the restart)" not in text, name
        assert "allowlist until the gateway restarts, as it does" not in text, name
        assert "or when a later Apply finds the former profile passing" in text, name
        assert "the other conditions for letting members in" in text, name


def test_the_readme_claims_for_the_history_backfill_only_what_it_keeps_out():
    """``history_backfill: false`` keeps the channel history out of members' turns, not the message a member replies
    to and its text attachments (``tests/contract/test_member_profile.py``); a reply to Hermes' expansion marks is
    ended, and Hermes keeps an ended turn's prepared text: the README says so where it says what holds."""
    section = " ".join(_readme().split("## Without the plugin", 1)[1].split("\n## ", 1)[0].split())
    assert "no text of other people" not in section
    assert "no channel history joins a member's turn" in section
    assert "The message a member replies to does" in section and "text attachments" in section
    assert "`--- Attached Context ---`" in section and "`withheld_prompt`" in section


def test_setting_descriptions_name_what_else_acts_on_them():
    schema = _manifest()["config_schema"]
    assert "template" in schema["frame_prompt"]["description"]          # a server's frame template replaces it
    assert "activation request" in schema["notify_operators"]["description"]
