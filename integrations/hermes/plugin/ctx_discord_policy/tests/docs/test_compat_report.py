"""The daily upstream compatibility run: ref selection, finding categories, issue updates, neutral text."""

from __future__ import annotations

import importlib.util
import json
import os
import re
import subprocess
import sys
from pathlib import Path

import pytest

from docs.test_workflow_scope import _load_yaml

ROOT = Path(__file__).resolve().parents[2]


@pytest.fixture(scope="module")
def report():
    spec = importlib.util.spec_from_file_location("dsp_compat_report", ROOT / "ci" / "compat_report.py")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


WORKFLOW = "hermes-ctx-discord-policy-upstream.yml"


def _workflow() -> Path:
    """The daily run's workflow: in the ctx repository's .github/workflows, above the plugin directory."""
    for base in (ROOT, *ROOT.parents):
        candidate = base / ".github" / "workflows" / WORKFLOW
        if candidate.is_file():
            return candidate
    raise AssertionError(f".github/workflows/{WORKFLOW} not found above {ROOT}")


def _release(tag, published, *, draft=False, prerelease=False):
    return {"tag_name": tag, "published_at": published, "draft": draft, "prerelease": prerelease}


def test_refs_are_the_last_published_releases_not_calendar_tags(report, tmp_path):
    releases = [
        _release("v0.23.1+canary.20261113T064447Z", "2026-11-13T08:06:48Z", prerelease=True),
        _release("v0.23.1", "2026-11-10T01:42:15Z"),
        _release("v0.23.0", "2026-11-05T21:32:33Z"),
        _release("v0.24.0", "2026-11-12T00:00:00Z", draft=True),
        _release("v0.22.7", "2026-11-03T21:53:16Z"),
        _release("v0.22.6", "2026-11-02T17:18:36Z"),
        _release("v2026.9.24", "2026-09-24T10:09:38Z"),   # sorts above every v0.x by version
        _release("v2026.9.21", "2026-09-21T18:10:55Z"),
        _release("nightly", "2026-11-14T00:00:00Z"),
    ]
    assert report.pick_refs(releases) == ["main", "v0.23.1", "v0.23.0", "v0.22.7"]
    path = tmp_path / "releases.jsonl"
    path.write_text("\n".join(json.dumps(r) for r in releases) + "\n", encoding="utf-8")
    out = tmp_path / "github_output"
    assert report.main(["refs", str(path), "--github-output", str(out)]) == 0
    assert out.read_text(encoding="utf-8").splitlines() == [
        'matrix=["main", "v0.23.1", "v0.23.0", "v0.22.7"]', "expect=main,v0.23.1,v0.23.0,v0.22.7"]
    path.write_text(json.dumps(releases[0]) + "\n" + json.dumps(releases[3]) + "\n", encoding="utf-8")
    assert report.main(["refs", str(path)]) == 1  # no published release: the refs job fails (and is reported)


def _junit(directory: Path, cases):
    directory.mkdir(parents=True, exist_ok=True)
    rows = []
    for classname, name, state in cases:
        inner = {"failed": '<failure message="assert False @someone">trace</failure>',
                 "error": '<error message="boom"/>', "skipped": '<skipped message="skip"/>'}.get(state, "")
        rows.append(f'<testcase classname="{classname}" name="{name}">{inner}</testcase>')
    (directory / "junit.xml").write_text(f'<testsuites><testsuite name="pytest">{"".join(rows)}</testsuite></testsuites>',
                                         encoding="utf-8")


def _findings(rep, category):
    return sorted((f["ref"], f["key"]) for f in rep["findings"] if f["category"] == category)


def test_findings_are_sorted_into_security_comfort_and_infrastructure(report, tmp_path):
    good = tmp_path / "compat-main"
    _junit(good, [("tests.contract.test_without_plugin", "test_a_member_turn_runs_in_the_member_profile", "passed"),
                  ("tests.contract.test_ui_contract", "test_factory_signature", "passed")])
    (good / "contract-main.json").write_text(json.dumps({"hermes_sha": "a" * 40}), encoding="utf-8")

    bad = tmp_path / "compat-v0.23.1"
    _junit(bad, [("tests.contract.test_without_plugin", "test_members_cannot_answer_the_operators_cards", "failed"),
                 ("tests.contract.test_with_plugin", "test_gate", "skipped"),
                 ("tests.contract.test_ui_contract", "test_components", "failed"),
                 ("tests.contract.test_dashboard_api", "test_x[y]", "error"),
                 ("tests.contract.test_new_thing", "test_something", "failed")])
    (tmp_path / "compat-v0.23.0").mkdir()                                            # job died before pytest

    rep = report.summarize(tmp_path, ["main", "v0.23.1", "v0.23.0"])
    assert _findings(rep, "security") == sorted([
        ("v0.23.1", "test:tests.contract.test_new_thing::test_something:failed"),
        ("v0.23.1", "test:tests.contract.test_with_plugin::test_gate:skipped"),
        ("v0.23.1", "test:tests.contract.test_without_plugin::test_members_cannot_answer_the_operators_cards:failed")])
    assert _findings(rep, "comfort") == sorted([
        ("v0.23.1", "test:tests.contract.test_dashboard_api::test_x[y]:error"),
        ("v0.23.1", "test:tests.contract.test_ui_contract::test_components:failed")])
    assert _findings(rep, "infrastructure") == [("v0.23.0", "no-results")]
    assert not any(f["ref"] == "main" for f in rep["findings"])
    assert rep["refs"]["main"]["hermes_sha"] == "a" * 40
    summary = report.render_summary(rep)
    assert "2/2 contract tests passed" in summary

    missing = report.summarize(tmp_path, [], "failure")
    assert _findings(missing, "infrastructure") == [("-", "refs")]  # a failed refs job is never "no drift"


def test_a_part_of_the_suite_without_results_is_a_finding_and_the_others_count(report, tmp_path):
    """The daily run tests each ref in the parts of ``tests/contract/parts.json``, a job each: the results of all of
    them are the ref's, and a job that died leaves its part untested, not the ref passed."""
    parts = tmp_path / "parts.json"
    parts.write_text(json.dumps({"one": ["test_a.py"], "two": ["test_b.py"]}), encoding="utf-8")
    ref = tmp_path / "artifacts" / "compat-main"
    _junit(ref / "one", [("tests.contract.test_a", "test_x", "passed"), ("tests.contract.test_a", "test_y", "failed")])
    (ref / "one" / "contract-main.json").write_text(json.dumps({"hermes_sha": "b" * 40}), encoding="utf-8")
    out = tmp_path / "report.json"

    def run():
        assert report.main(["summarize", str(tmp_path / "artifacts"), "--expect", "main", "--out", str(out),
                            "--parts", str(parts)]) == 0
        return json.loads(out.read_text(encoding="utf-8"))

    rep = run()
    assert _findings(rep, "infrastructure") == [("main", "no-results:two")]
    assert _findings(rep, "security") == [("main", "test:tests.contract.test_a::test_y:failed")]
    assert report.untested(rep) == ["main"] and rep["refs"]["main"]["hermes_sha"] == "b" * 40
    _junit(ref / "two", [("tests.contract.test_b", "test_z", "passed")])
    rep = run()
    assert _findings(rep, "infrastructure") == [] and "2/3 contract tests passed" in report.render_summary(rep)
    _junit(ref / "two", [])
    assert _findings(run(), "infrastructure") == [("main", "no-tests:two")]


def test_issue_is_written_only_when_the_findings_change(report):
    one = [{"category": "security", "ref": "main", "key": "intervention:A5:off", "text": "A5 off: pid 123"}]
    same = [{"category": "security", "ref": "main", "key": "intervention:A5:off", "text": "A5 off: pid 456"}]
    more = one + [{"category": "security", "ref": "v0.23.1", "key": "intervention:A6:off", "text": "A6"}]
    assert report.plan("security", one, None) == "create"
    body = report.render_issue("security", one, {"refs": {}}, "https://example.invalid/run/1")
    issue = {"number": 7, "texts": [body]}
    assert report.plan("security", same, issue) is None               # unchanged (volatile text ignored)
    assert report.plan("security", more, issue) == "comment"
    issue["texts"].append(report.render_issue("security", more, {"refs": {}}, ""))
    assert report.plan("security", more, issue) is None
    assert report.plan("security", one, issue) == "comment"            # back to the earlier set is a change
    assert report.plan("security", [], issue) == "close"
    assert report.plan("security", [], None) is None
    assert report.plan("comfort", one, {"number": 8, "texts": [body]}) == "comment"  # markers are per category


def test_an_incomplete_run_never_closes_a_drift_issue(report, tmp_path):
    """Nothing tested is not "resolved": a failed ref selection or a ref without results keeps the security
    and comfort issues open, and a comment names what was not tested."""
    finding = {"category": "security", "ref": "v0.23.0", "key": "intervention:A5:off", "text": "A5 off"}
    issue = {"number": 1, "texts": [report.render_issue("security", [finding], {"refs": {}}, "")]}

    no_refs = report.summarize(tmp_path, [], "failure")
    assert report.untested(no_refs) == ["-"]
    for category in ("security", "comfort"):
        assert report.plan(category, [], issue, complete=False) is None
    assert report.plan("infrastructure", [f for f in no_refs["findings"]], None, complete=False) == "create"

    good = tmp_path / "compat-main"
    _junit(good, [("tests.contract.test_without_plugin", "test_the_plugin_is_not_loaded", "passed")])
    (tmp_path / "compat-v0.23.0").mkdir()                                  # that job died before pytest
    partial = report.summarize(tmp_path, ["main", "v0.23.0"])
    assert report.untested(partial) == ["v0.23.0"] and _findings(partial, "security") == []
    assert report.plan("security", [], issue, complete=False) is None
    assert report.plan("security", [], issue, complete=True) == "close"
    other = [{"category": "security", "ref": "main", "key": "intervention:A6:off", "text": "A6 off"}]
    assert report.plan("security", other, issue, complete=False) == "comment"  # new findings still arrive
    body = report.render_issue("security", other, partial, "", untested=report.untested(partial))
    assert "Not tested in this run: `v0.23.0`" in body
    body = report.render_issue("security", other, no_refs, "", untested=report.untested(no_refs))
    assert "Not tested in this run: the ref selection" in body


SECOND = "tests.second_hermes.test_refused_pictures"


def test_what_the_suite_of_the_second_hermes_finds_is_a_category_of_its_own(report, tmp_path, capsys):
    """It opens an issue as the others do and does not turn the run red; and nothing of it is taken for a finding of the contract suite,
    nor for a gap in that one."""
    _junit(tmp_path / "compat-main", [("tests.contract.test_with_plugin", "test_gate", "passed")])
    _junit(tmp_path / "second-main", [(SECOND, "test_a", "passed"), (SECOND, "test_b[webp, transparent]", "failed"), (SECOND, "test_c", "skipped"),
                                      ("tests.second_hermes.test_second_hermes", "test_d_comfort", "error")])
    out = tmp_path / "report.json"
    assert report.main(["summarize", str(tmp_path), "--expect", "main", "--second", "main", "--out", str(out)]) == 0
    assert "`main`: 1/1 contract tests passed" in (said := capsys.readouterr().out) and "`main`: 1/4 second-Hermes tests passed" in said
    rep = json.loads(out.read_text(encoding="utf-8"))
    assert _findings(rep, "second") == sorted([
        ("main", f"test:{SECOND}::test_b[webp, transparent]:failed"), ("main", f"test:{SECOND}::test_c:skipped"),
        ("main", "test:tests.second_hermes.test_second_hermes::test_d_comfort:error")])
    assert {f["category"] for f in rep["findings"]} == {"second"} and report.untested(rep) == []
    assert report.main(["verdict", str(out)]) == 0 and "::warning::second main" in capsys.readouterr().out
    # The same set again says nothing, another one does, and none closes it: also in a run in which a contract job died.
    issue = {"number": 1, "texts": [report.render_issue("second", rep["findings"], rep, "")]}
    assert report.plan("second", rep["findings"], None) == "create" and report.plan("second", rep["findings"], issue) is None
    assert report.plan("second", rep["findings"][:1], issue) == "comment" and report.plan("second", [], issue, complete=False) == "close"


@pytest.mark.parametrize("own, named", [({"hermes_sha": "b" * 40}, " @ `bbbbbbbbbb`"), (None, "")])
def test_an_issue_of_the_second_hermes_names_the_commit_its_own_job_had(report, tmp_path, own, named):
    """Hermes' main moves between the checkouts of two jobs, and one of them can be run again alone."""
    _junit(tmp_path / "compat-main", [("tests.contract.test_with_plugin", "test_gate", "failed")])
    _junit(tmp_path / "second-main", [(SECOND, "test_a", "failed")])
    (tmp_path / "compat-main" / "contract-main.json").write_text(json.dumps({"hermes_sha": "a" * 40}), encoding="utf-8")
    if own:
        (tmp_path / "second-main" / "hermes.json").write_text(json.dumps(own), encoding="utf-8")
    rep = report.summarize(tmp_path, ["main"], second=["main"])
    for category, commit in (("security", " @ `aaaaaaaaaa`"), ("second", named)):
        body = report.render_issue(category, [f for f in rep["findings"] if f["category"] == category], rep, "")
        assert f"- `main`{commit}: `tests." in body, body


@pytest.mark.parametrize("there, key", [("nothing", "no-results"), ("no tests", "no-tests"), ("half a file", "junit"),
                                        ("half a file, put aside", "no-results")])
def test_a_job_of_the_second_hermes_without_results_is_a_finding_there(report, tmp_path, there, key):
    _junit(tmp_path / "compat-main", [("tests.contract.test_with_plugin", "test_gate", "passed")])
    if there != "nothing":
        _junit(tmp_path / "second-main", [])
    if there.startswith("half a file"):
        (tmp_path / "second-main" / "junit.xml").write_text("<testsuites>", encoding="utf-8")
    if there.endswith("put aside"):
        (tmp_path / "second-main" / "junit.xml").rename(tmp_path / "second-main" / "junit-until-it-ended.xml")
    rep = report.summarize(tmp_path, ["main"], second=["main"])
    assert _findings(rep, "second") == [("main", key)] and len(rep["findings"]) == 1


@pytest.mark.parametrize("second, asked", [([], 3), (["main"], 4)])
def test_an_issue_of_the_second_hermes_is_left_alone_where_its_suite_was_not_to_run(report, tmp_path, monkeypatch, second, asked):
    _junit(tmp_path / "compat-main", [("tests.contract.test_with_plugin", "test_gate", "passed")])
    path, titles = tmp_path / "report.json", []
    path.write_text(json.dumps(report.summarize(tmp_path, ["main"], second=second)), encoding="utf-8")
    monkeypatch.setattr(report, "_gh", lambda *args: titles.append(args[args.index("--title") + 1] if "--title" in args else "") or "[]")
    assert report.main(["issues", str(path), "--repo", "o/r"]) == 0
    assert [title for title in titles if title] == ["Upstream drift: second Hermes"] * len(second) and titles.count("") == asked


def test_text_from_upstream_runs_is_neutralised(report):
    hostile = "ping @everyone and @maintainer ```\n# Heading\n<img src=x> [link](https://x) #12"
    text = report.neutral(hostile)
    assert text.startswith("`") and text.endswith("`") and text.count("`") == 2
    assert "@everyone" not in text and "@maintainer" not in text and "\n" not in text
    assert len(report.neutral("x" * 5000)) <= report.TEXT_LIMIT + 2
    body = report.render_issue("security", [{"category": "security", "ref": "main", "key": "k", "text": hostile}],
                               {"refs": {"main": {"hermes_sha": "@sha" + "0" * 40}}}, "")
    assert "@everyone" not in body and "@sha" not in body


def test_verdict_turns_the_run_red_for_security_and_infrastructure_only(report, tmp_path, capsys):
    path = tmp_path / "report.json"
    for findings, code in (([], 0), ([{"category": "comfort", "ref": "main", "key": "k", "text": "K2 fallback"}], 0),
                           ([{"category": "security", "ref": "main", "key": "k", "text": "A5 off"}], 1),
                           ([{"category": "infrastructure", "ref": "-", "key": "refs", "text": "refs"}], 1)):
        path.write_text(json.dumps({"refs": {}, "expect": [], "findings": findings}), encoding="utf-8")
        assert report.main(["verdict", str(path)]) == code
    assert "::error::infrastructure" in capsys.readouterr().out


def test_issues_carry_label_and_title_prefix_in_a_shared_repository(report, tmp_path, monkeypatch):
    path = tmp_path / "report.json"
    path.write_text(json.dumps({"refs": {}, "expect": ["main"], "findings": [
        {"category": "security", "ref": "main", "key": "k", "text": "A5 off"}]}), encoding="utf-8")
    calls = []

    def gh(*args):
        calls.append(args)
        return "[]"

    monkeypatch.setattr(report, "_gh", gh)
    assert report.main(["issues", str(path), "--repo", "o/r", "--label", "plugin-x",
                        "--title-prefix", "plugin-x: "]) == 0
    listed = [c for c in calls if c[:2] == ("issue", "list")]
    created = [c for c in calls if c[:2] == ("issue", "create")]
    assert len(listed) == 3 and all(c[c.index("--label") + 1] == "plugin-x" for c in listed)
    assert all('"plugin-x: ' in c[c.index("--search") + 1] for c in listed)
    assert len(created) == 1 and created[0][created[0].index("--title") + 1] == "plugin-x: Upstream drift: security"
    assert created[0][created[0].index("--label") + 1] == "plugin-x"
    calls.clear()
    assert report.main(["issues", str(path), "--repo", "o/r"]) == 0
    assert not any("--label" in c for c in calls)
    assert [c[c.index("--title") + 1] for c in calls if c[:2] == ("issue", "create")] == ["Upstream drift: security"]


def test_workflow_wires_the_report(report):
    text = _workflow().read_text(encoding="utf-8")
    assert "repos/NousResearch/hermes-agent/releases" in text and "git ls-remote" not in text
    assert 'CONTRACT_OUT: ${{ github.workspace }}/out/compat-${{ matrix.ref }}/${{ matrix.part }}\n' in text
    assert '--junitxml="$CONTRACT_OUT/junit.xml"' in text and "continue-on-error" not in text
    # One artifact per job, each holding its own compat-<ref>/<part>/ directory, merged on download: with a single
    # artifact (the other jobs died before pytest) download-artifact would otherwise unpack it flat.
    assert "name: compat-${{ matrix.ref }}-${{ matrix.part }}\n" in text
    assert "path: out/" in text and "merge-multiple: true" in text
    assert "--parts tests/contract/parts.json --second main\n" in text        # a part whose job died is a finding
    assert "concurrency:" in text and "REFS_RESULT: ${{ needs.refs.result }}" in text
    assert text.count("issues: write") == 1
    assert '--label ctx_discord_policy --title-prefix "ctx_discord_policy: "' in text
    for step in ("summarize", "issues", "verdict"):
        assert f"ci/compat_report.py {step}" in text


def test_the_daily_run_has_the_suite_of_the_second_hermes_at_main(report):
    """All of it; what it says is in the file the report reads, and neither a red test nor one without an end makes the job red."""
    jobs = _load_yaml(_workflow().read_text(encoding="utf-8"))["jobs"]
    job = jobs["second-hermes"]
    assert "second-hermes" in jobs["report"]["needs"] and "strategy" not in job and "if" not in job
    steps = {step["name"]: step for step in job["steps"] if "name" in step}
    checkout, tests = steps["Check out Hermes at main"], steps["The broker with a real second Hermes"]
    assert checkout["env"]["HERMES_REF"] == "main" and tests["env"]["DSP_CONTRACT_REQUIRED"] == "1" and "if" not in tests
    assert checkout["run"] == next(step["run"] for step in jobs["contract"]["steps"] if "Check out Hermes" in step.get("name", ""))
    assert tests["env"]["SECOND_OUT"].endswith("/out/second-main") and '--junitxml="$SECOND_OUT/junit.xml"' in tests["run"]
    assert " -m pytest -q -rfEs --durations=20 tests/second_hermes " in tests["run"] and "|| rc=$?" in tests["run"]
    seconds = int(re.search(r"^timeout (\d+) ", tests["run"], re.MULTILINE)[1])
    assert seconds < job["timeout-minutes"] * 60
    assert 'echo "HERMES_SHA=$(git rev-parse HEAD)" >> "$GITHUB_ENV"\n' in steps["Hermes environment (locked dependencies + discord extra)"]["run"]
    assert steps["Upload results"]["if"] == "${{ always() }}" and steps["Upload results"]["with"]["path"] == "out/"


ENDS = """
import os
import pytest


def test_one():
    pass


def test_two():
    {}


def test_three():
    pass
"""


FAILED_THEN_OVER = """assert False


def test_then():
    pytest.exit('over', returncode=3)"""


def _run_the_tests_of(name: str, tmp_path: Path, suite: str, two: str, **given: str) -> subprocess.CompletedProcess:
    """The step of a job of the daily run that writes test results, as the runner starts it, with a suite of three tests. pytest writes
    its results also where it ends before the last test: all of them may have passed then, and they are not all."""
    jobs = _load_yaml(_workflow().read_text(encoding="utf-8"))["jobs"]
    steps = [(job, step) for job in jobs for step in jobs[job]["steps"] if "--junitxml" in step.get("run", "")]
    assert [job for job, _ in steps] == ["contract", "second-hermes"]           # the tests below run every such step
    step, values = dict(steps)[name], {"github.workspace": str(tmp_path), **given}
    (tmp_path / suite).mkdir(parents=True)
    (tmp_path / suite / "test_ends.py").write_text(ENDS.format(two), encoding="utf-8")
    (tmp_path / "hermes-agent").mkdir()
    (tmp_path / "hermes-agent" / ".venv").symlink_to(sys.prefix)
    (tmp_path / "step.sh").write_text(step["run"], encoding="utf-8")
    env = {key: re.sub(r"\$\{\{ (.+?) \}\}", lambda found: values[found[1]], value) for key, value in step["env"].items()}
    return subprocess.run(["bash", "--noprofile", "--norc", "-eo", "pipefail", "step.sh"], cwd=tmp_path, capture_output=True, text=True,
                          env={"PATH": os.environ["PATH"], "RUNNER_TEMP": str(tmp_path), "HERMES_SHA": "c" * 40, **env})


@pytest.mark.parametrize("two, code, passed, done", [
    ("pass", 0, 3, ["close"]), ("assert False", 1, 2, ["comment"]), ("pytest.exit('over', returncode=3)", 3, 0, ["create"]),
    ("raise KeyboardInterrupt", 2, 0, ["create"]), ("os.kill(os.getpid(), 9)", 137, 0, ["create"]),
    (FAILED_THEN_OVER, 3, 0, ["comment", "create"])])
def test_a_part_of_the_contract_suite_that_ended_early_closes_no_issue(report, tmp_path, monkeypatch, two, code, passed, done):
    """The other parts passed, and the issue of the protection is open. The run opens the one of a job without results beside it, and
    a test that failed before the end is a finding as it is in a whole suite."""
    jobs, out, path, calls = _load_yaml(_workflow().read_text(encoding="utf-8"))["jobs"], tmp_path / "out", tmp_path / "report.json", []
    part, *others = jobs["contract"]["strategy"]["matrix"]["part"]
    ran = _run_the_tests_of("contract", tmp_path, "tests/contract", two, **{"matrix.ref": "main", "matrix.part": part})
    assert ran.returncode == code, ran                                          # the job is as red as its tests
    for other in others:
        _junit(out / "compat-main" / other, [("tests.contract.test_with_plugin", "test_gate", "passed")])
    assert report.main(["summarize", str(out), "--expect", "main", "--parts", str(ROOT / "tests" / "contract" / "parts.json"),
                        "--out", str(path)]) == 0
    monkeypatch.setattr(report, "_gh", _fake_gh(report.TITLES["security"], {"user": BOT, "body": ""}, [], calls))
    assert report.main(["issues", str(path), "--repo", "o/r"]) == 0
    assert [call[1] for call in calls if call[0] == "issue" and call[1] != "list"] == done, ran
    rep = json.loads(path.read_text(encoding="utf-8"))
    assert _findings(rep, "infrastructure") == ([("main", f"no-results:{part}")] if "create" in done else []), ran
    assert _findings(rep, "security") == ([("main", "test:tests.contract.test_ends::test_two:failed")] if "comment" in done else []), ran
    assert sum(case["state"] == "passed" for case in rep["refs"]["main"]["tests"]) == len(others) + passed


@pytest.mark.parametrize("two, found, then", [
    ("pass", [], "close"), ("assert False", ["test:tests.second_hermes.test_ends::test_two:failed"], "comment"),
    ("pytest.exit('over', returncode=3)", ["no-results"], "comment"), ("raise KeyboardInterrupt", ["no-results"], "comment"),
    ("os.kill(os.getpid(), 9)", ["no-results"], "comment"),
    (FAILED_THEN_OVER, ["no-results", "test:tests.second_hermes.test_ends::test_two:failed"], "comment")])
def test_a_run_of_the_second_hermes_that_ended_early_closes_no_issue(report, tmp_path, two, found, then):
    out = tmp_path / "out"
    ran = _run_the_tests_of("second-hermes", tmp_path, "tests/second_hermes", two)
    assert ran.returncode == 0 and ("::warning::" in ran.stdout) is bool(found), ran       # the job stays green
    _junit(out / "compat-main", [("tests.contract.test_with_plugin", "test_gate", "passed")])
    rep = report.summarize(out, ["main"], second=["main"])
    assert _findings(rep, "second") == [("main", key) for key in found], (rep["findings"], ran)
    assert report.plan("second", rep["findings"], {"number": 1, "texts": []}) == then
    assert rep["second"]["main"]["hermes_sha"] == "c" * 40         # whatever became of the tests


def _forge_setup(report):
    """An open security issue the run opened for yesterday's finding set, and today's (predictable) set."""
    old = [{"category": "security", "ref": "v0.23.1", "key": "intervention:A5:off", "text": "A5 off"}]
    new = [{"category": "security", "ref": "main", "key": "intervention:A7:off", "text": "A7 off: probe failed"}]
    body = report.render_issue("security", old, {"refs": {}}, "")
    forged = f"thanks for the report <!-- dsp-compat:security:{report.fingerprint(new)} -->"
    return new, body, forged


BOT = {"login": "github-actions[bot]", "type": "Bot"}
MALLORY = {"login": "mallory", "type": "User"}


def test_only_the_runs_own_texts_carry_markers(report):
    """Anyone can comment on an issue: a marker in a foreign comment (or in a body the bot did not write) must
    not make the run believe its findings were already reported."""
    new, body, forged = _forge_setup(report)
    own = report.render_issue("security", new, {"refs": {}}, "")
    issue = {"user": BOT, "body": body}
    assert report.run_texts(issue, [{"user": MALLORY, "body": forged}]) == [body]
    assert report.run_texts(issue, [{"user": {"login": "github-actions[bot]", "type": "User"}, "body": forged}]) == [body]
    assert report.run_texts({"user": MALLORY, "body": forged}, []) == []
    other_app = {"login": "github-actions-helper[bot]", "type": "Bot"}     # another app installed on the repo
    assert report.run_texts(issue, [{"user": other_app, "body": forged}]) == [body]
    assert report.run_texts(issue, [{"user": MALLORY, "body": forged}, {"user": BOT, "body": own}]) == [body, own]
    assert report.plan("security", new, {"number": 1, "texts": report.run_texts(
        issue, [{"user": MALLORY, "body": forged}])}) == "comment"
    assert report.plan("security", new, {"number": 1, "texts": report.run_texts(
        issue, [{"user": BOT, "body": own}])}) is None


def _fake_gh(title, issue, comments, calls):
    """gh as the issues step calls it: the issue list, then the issue and its comments (REST shapes; the
    `issue view --json comments` shape too, with GraphQL's author)."""
    def gh(*args):
        calls.append(args)
        if args[:2] == ("issue", "list"):
            return json.dumps([{"number": 5, "title": title, "body": issue["body"]}])
        if args[:2] == ("issue", "view"):
            return json.dumps({"comments": [{"author": {"login": c["user"]["login"].removesuffix("[bot]")},
                                             "body": c["body"]} for c in comments]})
        if args[0] == "api" and args[-1].endswith("/issues/5"):
            return json.dumps(issue)
        if args[0] == "api" and "/issues/5/comments" in " ".join(args):
            return "".join(json.dumps({"user": c["user"], "body": c["body"]}) + "\n" for c in comments)
        return "[]"
    return gh


def test_a_forged_marker_in_a_comment_does_not_silence_the_issue(report, tmp_path, monkeypatch):
    new, body, forged = _forge_setup(report)
    path = tmp_path / "report.json"
    path.write_text(json.dumps({"refs": {}, "expect": ["main"], "findings": new}), encoding="utf-8")
    title = "ctx_discord_policy: Upstream drift: security"
    for comments, expected in (([{"user": MALLORY, "body": forged}], 1),
                               ([{"user": BOT, "body": report.render_issue("security", new, {"refs": {}}, "")}], 0)):
        calls = []
        monkeypatch.setattr(report, "_gh", _fake_gh(title, {"user": BOT, "body": body}, comments, calls))
        assert report.main(["issues", str(path), "--repo", "o/r", "--label", "ctx_discord_policy",
                            "--title-prefix", "ctx_discord_policy: "]) == 0
        commented = [c for c in calls if c[:2] == ("issue", "comment")]
        assert len(commented) == expected, (comments, calls)


def _hostile_gh(title, issue, records, calls):
    """gh as the issues step calls it, with the comment records exactly as given: raw lines, so a record can hold
    characters Python counts as line breaks (U+0085, U+2028, U+2029) inside its strings, or be no JSON at all."""
    def gh(*args):
        calls.append(args)
        if args[:2] == ("issue", "list"):
            return json.dumps([{"number": 5, "title": title}])
        if args[0] == "api" and args[-1].endswith("/issues/5"):
            return json.dumps(issue)
        if args[0] == "api" and "/issues/5/comments" in " ".join(args):
            return "".join(record + "\n" for record in records)
        return "[]"
    return gh


def test_no_foreign_comment_can_make_the_issue_step_fail(report, tmp_path, monkeypatch):
    """Anyone can comment on the drift issue; whatever they write, the run reads past it and still finds (or
    misses) its own marker. Line breaks Python knows inside a JSON string, a record that is no JSON, a record
    that is no object or lacks fields, and a very long text."""
    new, body, forged = _forge_setup(report)
    path = tmp_path / "report.json"
    path.write_text(json.dumps({"refs": {}, "expect": ["main"], "findings": new}), encoding="utf-8")
    title = "ctx_discord_policy: Upstream drift: security"
    own = report.render_issue("security", new, {"refs": {}}, "")
    breaks = f"a\u0085b\u2028c\u2029d {forged}"
    hostile = [
        json.dumps({"user": MALLORY, "body": breaks}, ensure_ascii=False),
        "not json at all {",
        json.dumps("a string, not an object"),
        json.dumps({}),
        json.dumps({"user": None, "body": None}),
        json.dumps({"user": {"login": "github-actions[bot]"}, "body": forged}),
        json.dumps({"user": MALLORY, "body": (forged + "x" * 1000) * 70}, ensure_ascii=False),
    ]
    # The run's own comment may carry such characters too (a reason text from upstream): it still counts.
    own_record = json.dumps({"user": BOT, "body": own + "\u0085\u2028 reason"}, ensure_ascii=False)
    for records, expected in ((hostile, 1), (hostile + [own_record], 0)):
        calls = []
        monkeypatch.setattr(report, "_gh", _hostile_gh(title, {"user": BOT, "body": body}, records, calls))
        assert report.main(["issues", str(path), "--repo", "o/r", "--label", "ctx_discord_policy",
                            "--title-prefix", "ctx_discord_policy: "]) == 0
        assert len([c for c in calls if c[:2] == ("issue", "comment")]) == expected
    monkeypatch.setattr(report, "_gh", _hostile_gh(title, ["an", "array"], hostile, []))
    assert report.main(["issues", str(path), "--repo", "o/r", "--label", "ctx_discord_policy",
                        "--title-prefix", "ctx_discord_policy: "]) == 0


def test_an_unclassified_hermes_key_is_a_security_finding(report, tmp_path):
    """tests/contract/test_config_keys.py fails when Hermes adds a configuration key the member-profile allowlist
    does not classify: always a security finding, whatever the test's name."""
    assert report.test_category("contract.test_config_keys", "test_every_key_of_hermes_defaults_is_classified") \
        == "security"
    assert report.test_category("tests.contract.test_config_keys", "test_x_comfort") == "security"
    assert report.test_category("contract.test_ui_contract", "test_x") == "comfort"
    _junit(tmp_path / "compat-main", [("contract.test_config_keys", "test_every_key_of_hermes_defaults_is_classified",
                                       "failed")])
    rep = report.summarize(tmp_path, ["main"])
    assert [(f["category"], f["ref"]) for f in rep["findings"]] == [("security", "main")]


def test_a_skipped_test_of_the_protection_turns_the_run_red_and_a_passed_one_does_not(report, tmp_path, capsys):
    """The count the contract job of a pull request shares with the daily run (#765): one ref, its results under
    ``compat-<ref>/junit.xml``. A skip is a finding whatever its reason says."""
    name = "test_red_a_credential_hermes_takes_from_a_members_env_is_a_finding_however_it_reads_the_file"
    for state, code in (("skipped", 1), ("failed", 1), ("passed", 0)):
        _junit(tmp_path / "compat-v1.0.8", [("tests.contract.test_reader_parity", name, state)])
        out = tmp_path / "report.json"
        assert report.main(["summarize", str(tmp_path), "--expect", "v1.0.8", "--out", str(out)]) == 0
        capsys.readouterr()
        assert report.main(["verdict", str(out)]) == code, state
        assert (f"::error::security v1.0.8: `tests.contract.test_reader_parity::{name} {state}" in capsys.readouterr().out) \
            is bool(code), state
