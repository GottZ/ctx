"""``CTXH_SHARD`` splits a suite without losing a test, and the workflows run every part.

The parts are taken from the collected list (``tests/conftest.py``), so a new test file needs no entry anywhere. What
can go wrong is the other side: a workflow that asks for parts of 4 and starts only three of them.
"""

from __future__ import annotations

import os
import re
import subprocess
import sys
from collections import Counter
from pathlib import Path

import pytest

from ctx_handover.tests.conftest import PLUGIN_ROOT, shard_of

WORKFLOWS = ("hermes-ctx-handover.yml", "hermes-ctx-handover-upstream.yml")


def _collect(suite: str, tmp_path: Path, shard: str = "") -> list[str]:
    env = {k: v for k, v in os.environ.items() if not k.startswith("CTXH_")}
    env["PYTHONPATH"] = os.pathsep.join(p for p in sys.path if p)
    if shard:
        env["CTXH_SHARD"] = shard
    out = subprocess.run(  # noqa: S603
        [sys.executable, "-m", "pytest", f"tests/{suite}", "--collect-only", "-q", f"--basetemp={tmp_path / 'c'}"],
        cwd=PLUGIN_ROOT, env=env, capture_output=True, text=True, timeout=600,
    )  # fmt: skip
    assert out.returncode == 0, out.stdout[-2000:] + out.stderr[-2000:]
    return [line for line in out.stdout.splitlines() if "::" in line and not line.startswith(" ")]


@pytest.mark.parametrize(("suite", "parts"), [("integration", 4), ("unit", 2)])
def test_the_parts_are_the_suite(suite, parts, tmp_path):
    """★ The parts together are the whole suite, no test twice, none missing. Mutant: ``n % parts != part`` in
    ``pytest_collection_modifyitems``."""
    whole = _collect(suite, tmp_path)
    split = [_collect(suite, tmp_path, f"{i}/{parts}") for i in range(1, parts + 1)]
    assert len(whole) > 100
    assert Counter(t for part in split for t in part) == Counter(whole)
    assert max(map(len, split)) - min(map(len, split)) <= 1


@pytest.mark.parametrize("value", ["0/3", "4/3", "3", "a/b", "1/0", "-1/3", "1/3/5", " 1/3"])
def test_a_part_that_does_not_exist_is_an_error(value):
    with pytest.raises(pytest.UsageError):
        shard_of(value)


@pytest.mark.parametrize("name", WORKFLOWS)
def test_the_workflow_starts_every_part(name):
    """★ Per suite the matrix of the workflow names parts of one split, each once, none missing. Mutant: a part taken
    out of the matrix."""
    path = next((p / ".github" / "workflows" / name for p in PLUGIN_ROOT.parents if (p / ".github").is_dir()), None)
    if path is None or not path.is_file():
        pytest.skip("not a checkout of the repository (an installed plugin)")
    entries = re.findall(r"^\s*-?\s*\{\s*suite: (\w+)(?:, part: (\d+/\d+))?", path.read_text(encoding="utf-8"), re.M)
    by_suite: dict[str, list[str]] = {}
    for suite, part in entries:
        by_suite.setdefault(suite, []).append(part)
    assert set(by_suite) == {"validate", "unit", "integration"} and by_suite["validate"] == [""]
    for suite in ("unit", "integration"):
        parts = sorted(shard_of(p) for p in by_suite[suite])
        assert parts == [(i, parts[0][1]) for i in range(1, parts[0][1] + 1)], (suite, by_suite[suite])
