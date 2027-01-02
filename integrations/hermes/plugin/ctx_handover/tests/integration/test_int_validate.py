"""``hermes plugins validate`` on this plugin tree (TESTPLAN §3 ``test_int_validate_plugin``; BRIEF D15/D16,
catalog gate).

The real CLI of the upstream venv runs with a disposable home (never the user's ``~/.hermes``). Expected: the
validation passes, every check is ok, and every warning is one of the justified findings below — each pinned to
the file and the construct it was justified for, so a new finding at another place fails the test."""

from __future__ import annotations

import importlib.util
import json
import re
import shutil
from pathlib import Path

import pytest

from ctx_handover.tests.integration._int2_helpers import PLUGIN_ROOT, hermes_cli
from ctx_handover.tests.integration.harness import Home

#: ``(scanner finding, file relative to the plugin root)`` → (text the reported line must contain, justification).
JUSTIFIED = {
    ("proc_access", "engine/lock.py"): (
        "/proc/self/ns/pid",
        "read-only readlink of the own PID namespace for the turn-lease holder stamp, the core's own format "
        "(DESIGN §7.2): a dead holder is freed at once instead of after the TTL [LAB L6]",
    ),
    ("proc_access", "engine/ledger.py"): (
        "/proc/self/ns/pid",
        "read-only reads of the boot id and the own PID-namespace inode for the ledger's job-owner stamp "
        "(G-prime): a row whose owner process is dead on this host is taken over at once instead of after "
        "the stale window; nothing is written under /proc",
    ),
    ("setuid_setgid", "tests/unit/E/test_filetree.py"): (
        "setuid",
        "unit test of cluster E proving that tree entries with setuid/setgid/sticky modes from a peer are skipped "
        "and reported, never created (SEC 2.3); test code, not shipped behaviour",
    ),
}
_FINDING = re.compile(r"([a-z_]+) \(([^():]+):(\d+)\)")
_PRIVATE = "private core imports "
_IMPORT = re.compile(r"\S+\.py:\d+ (\w+(?:\.\w+)*)")
#: Names Hermes lists as public since v0.23.3: the validator of an older one calls them private, and there the plugin
#: does without them (``hostcompat.hermes_version`` falls back to the version of the distribution).
LATER_PUBLIC = {"hermes_cli.version_info.hermes_user_agent"}


def _justify(warning: str, root: Path = PLUGIN_ROOT) -> list[str]:
    """Problems with one warning line about the plugin tree ``root`` (empty = fully justified)."""
    prefix = "security scan caution: "
    if warning.startswith(_PRIVATE) and importlib.util.find_spec("persistence_assembly") is None:
        names = _IMPORT.findall(warning)
        return [] if names and set(names) <= LATER_PUBLIC else [f"unjustified private import: {warning!r}"]
    if not warning.startswith(prefix):
        return [f"unjustified warning: {warning!r}"]
    problems = []
    summary = warning[len(prefix) :]
    findings = _FINDING.findall(summary)
    if not findings or ", ".join(f"{kind} ({shown}:{line})" for kind, shown, line in findings) != summary:
        return [f"unparsed security finding: {warning!r}"]
    for kind, shown, line in findings:
        file = shown
        if "/" not in shown:
            # Hermes up to v1.1.2 reports the file name alone: it stands for a file only when no other has this name
            found = (p.relative_to(root) for p in root.rglob("*") if p.name == shown)
            files = sorted(p.as_posix() for p in found if "__pycache__" not in p.parts)
            if len(files) != 1:
                problems.append(f"{kind} in {shown}:{line}, which is not one file of the plugin: {files}")
                continue
            file = files[0]
        entry = JUSTIFIED.get((kind, file))
        if entry is None:
            problems.append(f"unjustified finding {kind} in {file}:{line}")
            continue
        marker, _why = entry
        lines = (root / file).read_text(encoding="utf-8").splitlines()
        text = lines[int(line) - 1] if 0 < int(line) <= len(lines) else ""
        if marker not in text:
            problems.append(f"{kind} at {file}:{line} is not the justified construct ({marker!r}): {text!r}")
    return problems


def test_int_validate_plugin(tmp_path):
    validator = Home(tmp_path, "validator")
    res = hermes_cli(validator, "plugins", "validate", str(PLUGIN_ROOT), "--json")
    assert res.returncode == 0, (res.returncode, res.stdout[-3000:], res.stderr[-3000:])
    report = json.loads(res.stdout)
    assert report["ok"] is True, report
    failed = [c for c in report["checks"] if not c["ok"]]
    assert not failed, failed
    problems = [p for w in report.get("warnings") or () for p in _justify(w)]
    assert not problems, (problems, report.get("warnings"))


@pytest.mark.parametrize("reported", ["path", "name"])
@pytest.mark.parametrize(
    "other", ["ledger.py", "dashboard/ledger.py", "tests/engine/ledger.py", "engine (copy)/ledger.py"]
)
def test_a_justification_holds_for_its_file_only(tmp_path, other, reported):
    """The construct justified for ``engine/ledger.py`` stays a problem in another file of that name, next to the
    justified one and alone, whether Hermes reports the path of a finding (v1.1.3 and later) or the file name."""
    root = tmp_path / "plugin"

    def problems() -> list[str]:
        files = (p.relative_to(root).as_posix() if reported == "path" else p.name for p in root.rglob("ledger.py"))
        return _justify("security scan caution: " + ", ".join(sorted({f"proc_access ({f}:1)" for f in files})), root)

    justified, second = root / "engine/ledger.py", root / other
    justified.parent.mkdir(parents=True)
    justified.write_text('os.readlink("/proc/self/ns/pid")\n', encoding="utf-8")
    assert problems() == []
    second.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy(justified, second)
    [problem] = problems()
    assert other in problem
    justified.unlink()
    [problem] = problems()
    assert other in problem
