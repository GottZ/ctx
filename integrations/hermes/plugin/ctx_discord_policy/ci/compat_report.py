#!/usr/bin/env python3
"""The daily Hermes compatibility run: which refs to test, what their contract runs say, and the issues.

Subcommands (used by ``.github/workflows/hermes-ctx-discord-policy-upstream.yml`` of the ctx repository):

``refs RELEASES.jsonl [--count N] [--github-output FILE]``
    Upstream ``main`` plus the last N published releases. Input: one release per line as the GitHub
    releases API returns it (``tag_name``, ``draft``, ``prerelease``, ``published_at``). Only
    ``vMAJOR.MINOR.PATCH`` tags of non-draft, non-prerelease releases count, ordered by publication
    (Hermes also publishes calendar-named tags such as ``v2026.9.24``; ordering by version would pick those).

``summarize ARTIFACTS --expect main,v1.2.3 --refs-result R --out report.json [--summary FILE] [--parts parts.json] [--second main]``
    Reads, per ref, ``compat-<ref>/junit.xml`` (every contract test), or with ``--parts``
    ``compat-<ref>/<part>/junit.xml`` for each part of the suite the file names (``tests/contract/parts.json``: a job
    runs one), where a part without results is a finding of its own; and sorts every finding into one category:
    ``security`` (a failed or skipped contract test of the protection: Hermes' own gates on the configuration the
    plugin writes, the plugin's hooks on real Hermes, the install scan, a Hermes configuration key the
    member-profile allowlist does not classify), ``comfort`` (a failed test of
    ``/policy`` or the settings page), ``infrastructure`` (no refs, a ref whose job produced no test results).
    ``--second`` names the refs whose suite of the second Hermes ran as well (``tests/second_hermes``, off by default for an operator):
    ``second-<ref>/junit.xml``, and ``second-<ref>/hermes.json`` with the commit of Hermes that job had. All it finds is in a
    category of its own, ``second``: a test that failed or was skipped, and a job without results.
    A job whose tests ended early is one without results: it puts its file aside as ``junit-until-it-ended.xml``, where the tests that
    passed say nothing of the whole. One that failed or was skipped there is a finding as well.
    A skipped contract test is a finding because it checked nothing on that ref: a skip cannot say whether the ref
    lacks the case or Hermes renamed what the test looks for. So a contract test does not skip on a ref this run
    tests where the property it holds can be stated there; it asserts what that Hermes does instead. The contract
    job of a pull request counts the same way (``hermes-ctx-discord-policy.yml``).

``issues report.json --repo OWNER/NAME [--run-url URL] [--label L] [--title-prefix T] [--dry-run]``
    One issue per category with a fixed title (``--title-prefix`` in front of it; ``--label`` on every issue
    the run opens and as a filter when it looks for the open one, for a repository shared with other work).
    A new finding set opens or comments the issue; the same set
    as last time adds nothing (the last set is read from markers in what the run itself wrote: the body of an
    issue the workflow bot opened and the bot's own comments, never from anyone else's comment); no findings
    close an open issue, but only after a complete run: while a ref
    went untested (infrastructure finding), the security and comfort issues stay open and a comment names the
    untested refs. The issue of ``second`` goes by its own suite alone, and only where that was to run. Text that came out of a run against upstream code is neutralised before it reaches an issue
    (code spans, no mentions, bounded length).

``verdict report.json``
    Exit 1 when there are security or infrastructure findings (the run turns red), else 0. ``second`` and ``comfort`` are warnings.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import subprocess
import sys
import xml.etree.ElementTree as ET
from pathlib import Path
from typing import Any, Iterable, Optional

RELEASE_TAG = re.compile(r"v\d+\.\d+\.\d+")
REF_NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,63}")
COMFORT_TESTS = {"test_ui_contract", "test_dashboard_api", "test_dashboard_sources_contract",
                 "test_dashboard_desktop"}
# Always security, whatever a test's name says: a key of Hermes the member-profile allowlist does not know.
SECURITY_TESTS = {"test_config_keys"}
COMFORT_SUFFIX = "_comfort"
SECOND = "second"
CATEGORIES = ("security", "comfort", "infrastructure", SECOND)
TITLES = {
    "security": "Upstream drift: security",
    "comfort": "Upstream drift: comfort",
    "infrastructure": "Upstream compatibility run failed",
    SECOND: "Upstream drift: second Hermes",
}
ENDED_EARLY = "junit-until-it-ended.xml"
MARKER = re.compile(rf"<!-- dsp-compat:({'|'.join(CATEGORIES)}):([0-9a-f]{{16}}|none) -->")
# The account the workflow's GITHUB_TOKEN writes as (REST: user.login, user.type "Bot"). A user login can hold
# neither "[" nor "]", so nobody else can carry this name.
BOT_LOGIN = "github-actions[bot]"
REPO_NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+")
TEXT_LIMIT = 300


# ── refs ─────────────────────────────────────────────────────────────────────────────────────────────


def pick_refs(releases: Iterable[dict], count: int = 3) -> list[str]:
    usable = [r for r in releases if isinstance(r, dict) and not r.get("draft") and not r.get("prerelease")
              and isinstance(r.get("tag_name"), str) and RELEASE_TAG.fullmatch(r["tag_name"])
              and isinstance(r.get("published_at"), str)]
    usable.sort(key=lambda r: r["published_at"], reverse=True)
    tags: list[str] = []
    for release in usable:
        if release["tag_name"] not in tags:
            tags.append(release["tag_name"])
    return ["main"] + tags[:count]


def _read_jsonl(path: Path) -> list[dict]:
    out = []
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if line:
            out.append(json.loads(line))
    return out


def cmd_refs(args: argparse.Namespace) -> int:
    refs = pick_refs(_read_jsonl(args.releases), args.count)
    if len(refs) < 2:
        print("no published release found", file=sys.stderr)
        return 1
    print("refs:", ", ".join(refs))
    if args.github_output:
        with open(args.github_output, "a", encoding="utf-8") as fh:
            fh.write(f"matrix={json.dumps(refs)}\nexpect={','.join(refs)}\n")
    return 0


# ── summarize ────────────────────────────────────────────────────────────────────────────────────────


def test_category(classname: str, name: str) -> str:
    module = classname.rsplit(".", 1)[-1]
    base = name.split("[", 1)[0]
    if module in SECURITY_TESTS:
        return "security"
    return "comfort" if module in COMFORT_TESTS or base.endswith(COMFORT_SUFFIX) else "security"


def read_junit(path: Path) -> list[dict]:
    """Every test case with its state: passed | failed | error | skipped."""
    cases = []
    for case in ET.parse(path).getroot().iter("testcase"):
        state, message = "passed", ""
        for tag in ("failure", "error", "skipped"):
            node = case.find(tag)
            if node is not None:
                state = {"failure": "failed", "error": "error", "skipped": "skipped"}[tag]
                message = node.get("message") or (node.text or "")
                break
        cases.append({"classname": case.get("classname", ""), "name": case.get("name", ""), "state": state,
                      "message": message})
    return cases


def _finding(category: str, ref: str, key: str, text: str) -> dict:
    return {"category": category, "ref": ref, "key": key, "text": text}


def _read_results(directory: Path, ref: str, part: str, findings: list[dict], category: str = "infrastructure",
                  what: str = "contract") -> list[dict]:
    """The test cases of one job's ``junit.xml``; a job without readable results is a finding. Of a run that ended early: those that
    did not pass."""
    junit = directory / part / "junit.xml"
    key, named = (f":{part}", f" (part {part})") if part else ("", "")
    if not junit.is_file():
        findings.append(_finding(category, ref, f"no-results{key}",
                                 f"the {what} job{named} produced no test results (checkout, environment or runner), or its tests ended early"))
        try:
            return [case for case in read_junit(junit.with_name(ENDED_EARLY)) if case["state"] != "passed"]
        except (OSError, ET.ParseError):
            return []
    try:
        tests = read_junit(junit)
    except ET.ParseError as exc:
        findings.append(_finding(category, ref, f"junit{key}", f"unreadable test results{named}: {exc}"))
        return []
    if not tests:
        findings.append(_finding(category, ref, f"no-tests{key}",
                                 f"the {what} run{named} collected no tests"))
    return tests


def _hermes_sha(directory: Path, names: str) -> str:
    """The commit of Hermes a job tested, from the files it wrote that down in."""
    sha = ""
    for path in sorted(directory.rglob(names)) if directory.is_dir() else []:
        try:
            sha = json.loads(path.read_text(encoding="utf-8")).get("hermes_sha", "") or ""
        except (OSError, ValueError, AttributeError):
            pass
    return sha


def _not_passed(category: Optional[str], ref: str, tests: list[dict]) -> list[dict]:
    """A finding for each test that did not pass. ``category``: None goes by the test."""
    return [_finding(category or test_category(case["classname"], case["name"]), ref,
                     f"test:{(nodeid := case['classname'] + '::' + case['name'])}:{case['state']}",
                     f"{nodeid} {case['state']}: {case['message'].splitlines()[0] if case['message'] else ''}")
            for case in tests if case["state"] != "passed"]


def summarize(artifacts: Path, expect: list[str], refs_result: str = "success",
              parts: Iterable[str] = ("",), second: Iterable[str] = ()) -> dict:
    findings: list[dict] = []
    refs: dict[str, dict] = {}
    if refs_result != "success" or not expect:
        findings.append(_finding("infrastructure", "-", "refs",
                                 f"the Hermes refs could not be determined (refs job: {refs_result or 'unknown'})"))
    for ref in expect:
        if not REF_NAME.fullmatch(ref):
            findings.append(_finding("infrastructure", "-", f"ref:{ref}", "a ref name outside the expected form"))
            continue
        directory = artifacts / f"compat-{ref}"
        entry = {"tests": [], "hermes_sha": _hermes_sha(directory, "contract-*.json")}
        refs[ref] = entry
        for part in parts:
            entry["tests"] += _read_results(directory, ref, part, findings)
        findings += _not_passed(None, ref, entry["tests"])
    of_second = {}
    for ref in second:
        directory = artifacts / f"second-{ref}"
        of_second[ref] = {"tests": _read_results(directory, ref, "", findings, SECOND, "second-Hermes"),
                          "hermes_sha": _hermes_sha(directory, "hermes.json")}
        findings += _not_passed(SECOND, ref, of_second[ref]["tests"])
    return {"refs": refs, "expect": expect, "findings": findings, "second": of_second}


def neutral(text: Any, limit: int = TEXT_LIMIT) -> str:
    """Text from a run against upstream code, safe in an issue or summary: one line, bounded, as a code span,
    no mention or reference can trigger."""
    value = re.sub(r"[\x00-\x1f\x7f\u2028\u2029]+", " ", str(text))
    value = value.replace("`", "'").replace("@", "@\u200b").strip()
    if len(value) > limit:
        value = value[: limit - 1] + "…"
    return f"`{value}`" if value else "``"


def render_summary(report: dict) -> str:
    refs = list(report["refs"])
    lines = ["## Hermes compatibility", ""]
    if refs:
        counts = []
        for ref in refs:
            tests = report["refs"][ref]["tests"]
            failed = sum(1 for t in tests if t["state"] != "passed")
            counts.append(f"{neutral(ref)}: {len(tests) - failed}/{len(tests)} contract tests passed")
        lines += ["", *[f"- {c}" for c in counts]]
    lines += [f"- {neutral(ref)}: {sum(t['state'] == 'passed' for t in entry['tests'])}/{len(entry['tests'])} second-Hermes tests passed"
              for ref, entry in report.get("second", {}).items()]
    for category in CATEGORIES:
        items = [f for f in report["findings"] if f["category"] == category]
        lines += ["", f"### {category}: " + (f"{len(items)} finding(s)" if items else "none")]
        lines += [f"- {neutral(f['ref'])} {neutral(f['text'])}" for f in items]
    return "\n".join(lines) + "\n"


def cmd_summarize(args: argparse.Namespace) -> int:
    expect = [r for r in (args.expect or "").split(",") if r]
    parts = list(json.loads(args.parts.read_text(encoding="utf-8"))) if args.parts else [""]
    report = summarize(args.artifacts, expect, args.refs_result, parts, [r for r in args.second.split(",") if r])
    args.out.write_text(json.dumps(report, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    text = render_summary(report)
    if args.summary:
        args.summary.write_text(text, encoding="utf-8")
    print(text)
    return 0


# ── issues ───────────────────────────────────────────────────────────────────────────────────────────


def fingerprint(findings: list[dict]) -> str:
    """Identity of a finding set: refs and what failed, never shas, pids, paths or reason texts."""
    keys = sorted({f"{f['ref']}|{f['key']}" for f in findings})
    return hashlib.sha256("\n".join(keys).encode("utf-8")).hexdigest()[:16] if keys else "none"


def last_marker(texts: Iterable[str], category: str) -> Optional[str]:
    found = None
    for text in texts:
        for match in MARKER.finditer(text or ""):
            if match.group(1) == category:
                found = match.group(2)
    return found


def run_texts(issue: dict, comments: Iterable[dict], bot: str = BOT_LOGIN) -> list[str]:
    """What the run itself wrote into an open issue, oldest first: the body of an issue the bot opened and the
    bot's own comments. A marker in anyone else's text (a comment quoting or forging one, a hand-made issue)
    never counts: it would let any commenter silence the next update."""
    def own(entry: Any) -> bool:
        user = entry.get("user") if isinstance(entry, dict) else None
        return isinstance(user, dict) and user.get("login") == bot and user.get("type") == "Bot"

    texts = [str(issue.get("body") or "")] if own(issue) else []
    return texts + [str(c.get("body") or "") for c in comments if own(c)]


def json_records(text: str) -> list[Any]:
    """The values ``gh --jq`` printed, one JSON document per line. A string inside one may hold any character,
    U+0085 and U+2028 included, which ``str.splitlines`` would cut at, so lines end at "\n" only (gh escapes
    that one inside strings). A line that is no JSON is skipped: it can only be someone else's text, and the bot
    then at worst comments once more; text anyone can write must never stop the run."""
    records = []
    for line in text.split("\n"):
        line = line.strip(" \t\r")
        if not line:
            continue
        try:
            records.append(json.loads(line))
        except ValueError:
            continue
    return records


def untested(report: dict) -> list[str]:
    """Refs this run could not test (``-``: the ref selection itself failed)."""
    return sorted({f["ref"] for f in report["findings"] if f["category"] == "infrastructure"})


def plan(category: str, findings: list[dict], issue: Optional[dict], *, complete: bool = True) -> Optional[str]:
    """``create`` | ``comment`` | ``close`` | None for one category, given its open issue (``{"number",
    "texts"}``: body and comments in order) or None. ``complete`` is False when a ref went untested: nothing
    tested is not "resolved", so only the infrastructure issue may then close, and that of the second Hermes, whose own gaps are
    findings of its own."""
    fp = fingerprint(findings)
    if not findings:
        if issue is None or not (complete or category in ("infrastructure", SECOND)):
            return None
        return "close"
    if issue is None:
        return "create"
    return None if last_marker(issue["texts"], category) == fp else "comment"


def render_issue(category: str, findings: list[dict], report: dict, run_url: str,
                 untested: Iterable[str] = (), titles: Optional[dict] = None) -> str:
    fp = fingerprint(findings)
    lines = [f"<!-- dsp-compat:{category}:{fp} -->"]
    if findings:
        lines.append(f"The daily compatibility run against Hermes found {len(findings)} {category} finding(s).")
    else:
        lines.append(f"The {category} findings are gone in the latest run.")
    gaps = ["the ref selection" if ref == "-" else neutral(ref) for ref in untested]
    if gaps:
        lines.append(f"Not tested in this run: {', '.join(gaps)} (see \"{(titles or TITLES)['infrastructure']}\").")
    if run_url:
        lines.append(f"Run: {run_url}")
    lines.append("")
    tested = report.get("second", {}) if category == SECOND else report["refs"]
    for f in findings:
        sha = (tested.get(f["ref"]) or {}).get("hermes_sha", "")
        lines.append(f"- {neutral(f['ref'])}{' @ ' + neutral(sha[:10]) if sha else ''}: {neutral(f['text'])}")
    return "\n".join(lines) + "\n"


def _gh(*args: str) -> str:
    return subprocess.run(["gh", *args], check=True, capture_output=True, text=True).stdout


def _open_issue(repo: str, title: str, label: str = "", bot: str = BOT_LOGIN) -> Optional[dict]:
    found = json.loads(_gh("issue", "list", "--repo", repo, "--state", "open", "--search", f'"{title}" in:title',
                           *(["--label", label] if label else []),
                           "--json", "number,title", "--limit", "20") or "[]")
    for issue in found:
        if issue.get("title") == title:
            number = int(issue["number"])
            # REST, not `gh issue view`: it names the author's account type, so a bot is told from a user.
            detail = json.loads(_gh("api", f"repos/{repo}/issues/{number}"))
            lines = _gh("api", "--paginate", f"repos/{repo}/issues/{number}/comments?per_page=100",
                        "--jq", ".[] | {user: {login: .user.login, type: .user.type}, body}")
            return {"number": number, "texts": run_texts(detail, json_records(lines), bot)}
    return None


def cmd_issues(args: argparse.Namespace) -> int:
    report = json.loads(args.report.read_text(encoding="utf-8"))
    if not REPO_NAME.fullmatch(args.repo):
        print(f"--repo {args.repo!r} is not OWNER/NAME", file=sys.stderr)
        return 2
    gaps = untested(report)
    titles = {category: args.title_prefix + text for category, text in TITLES.items()}
    for category in CATEGORIES:
        if category == SECOND and not report.get("second"):     # it was not to run: that says nothing about an open issue
            continue
        findings = [f for f in report["findings"] if f["category"] == category]
        title = titles[category]
        issue = None if args.dry_run else _open_issue(args.repo, title, args.label, args.bot_login)
        action = plan(category, findings, issue, complete=not gaps)
        body = render_issue(category, findings, report, args.run_url,
                            untested=() if category in ("infrastructure", SECOND) else gaps, titles=titles)
        print(f"{category}: {action or 'nothing to do'}")
        if args.dry_run or action is None:
            continue
        if action == "create":
            _gh("issue", "create", "--repo", args.repo, "--title", title, "--body", body,
                *(["--label", args.label] if args.label else []))
        elif action == "comment":
            _gh("issue", "comment", str(issue["number"]), "--repo", args.repo, "--body", body)
        elif action == "close":
            _gh("issue", "close", str(issue["number"]), "--repo", args.repo, "--comment", body)
    return 0


def cmd_verdict(args: argparse.Namespace) -> int:
    report = json.loads(args.report.read_text(encoding="utf-8"))
    red = [f for f in report["findings"] if f["category"] in ("security", "infrastructure")]
    for f in report["findings"]:
        level = "error" if f in red else "warning"
        print(f"::{level}::{f['category']} {f['ref']}: {neutral(f['text'], 200)}")
    return 1 if red else 0


def main(argv: Optional[list[str]] = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="command", required=True)
    refs = sub.add_parser("refs")
    refs.add_argument("releases", type=Path)
    refs.add_argument("--count", type=int, default=3)
    refs.add_argument("--github-output")
    summ = sub.add_parser("summarize")
    summ.add_argument("artifacts", type=Path)
    summ.add_argument("--expect", default="")
    summ.add_argument("--refs-result", default="success")
    summ.add_argument("--out", type=Path, required=True)
    summ.add_argument("--summary", type=Path)
    summ.add_argument("--parts", type=Path, help="the parts of the contract suite, each run by a job of its own")
    summ.add_argument("--second", default="", help="the refs whose suite of the second Hermes ran as well")
    iss = sub.add_parser("issues")
    iss.add_argument("report", type=Path)
    iss.add_argument("--repo", required=True)
    iss.add_argument("--run-url", default="")
    iss.add_argument("--label", default="", help="label of every issue this run opens, and the search filter")
    iss.add_argument("--title-prefix", default="", help="text in front of every issue title")
    iss.add_argument("--dry-run", action="store_true")
    iss.add_argument("--bot-login", default=BOT_LOGIN,
                     help="the account the run writes as; only its texts carry markers (default: %(default)s)")
    ver = sub.add_parser("verdict")
    ver.add_argument("report", type=Path)
    args = parser.parse_args(argv)
    return {"refs": cmd_refs, "summarize": cmd_summarize, "issues": cmd_issues, "verdict": cmd_verdict}[args.command](args)


if __name__ == "__main__":
    sys.exit(main())
