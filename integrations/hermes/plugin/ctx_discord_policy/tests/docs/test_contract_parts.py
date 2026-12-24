"""The contract suite runs in parts, a CI job each (``tests/contract/parts.json``): every test file of it is in
exactly one part, every part is a job of both workflows, and a run of a part refuses to start while a file is in none
or in two."""

from __future__ import annotations

import json
import os
import subprocess
import sys
from pathlib import Path

import pytest

from docs.test_workflow_scope import _load_yaml, _repo

ROOT = Path(__file__).resolve().parents[2]
CONTRACT = ROOT / "tests" / "contract"
WORKFLOWS = ("hermes-ctx-discord-policy.yml", "hermes-ctx-discord-policy-upstream.yml")


def _parts() -> dict[str, list[str]]:
    return json.loads((CONTRACT / "parts.json").read_text(encoding="utf-8"))


def _pytest(root: Path, part: str, *args: str) -> subprocess.CompletedProcess:
    env = {name: value for name, value in os.environ.items()
           if name not in ("HERMES_SRC", "CONTRACT_PART", "DSP_CONTRACT_REQUIRED", "PYTEST_ADDOPTS")}
    if part:
        env["CONTRACT_PART"] = part
    return subprocess.run([sys.executable, "-m", "pytest", "-q", "-p", "no:cacheprovider", "tests/contract", *args],
                          cwd=root, env=env, capture_output=True, text=True, timeout=120, check=False)


def test_every_contract_test_file_is_in_exactly_one_part():
    listed = sorted(name for files in _parts().values() for name in files)
    assert listed == sorted(path.relative_to(CONTRACT).as_posix() for path in CONTRACT.rglob("test_*.py"))
    assert all(_parts().values())


@pytest.mark.parametrize("name", WORKFLOWS)
def test_every_part_is_a_job_of_the_workflow(name):
    job = _load_yaml((_repo() / ".github" / "workflows" / name).read_text(encoding="utf-8"))["jobs"]["contract"]
    assert job["strategy"]["matrix"]["part"] == list(_parts()), name
    assert not {"include", "exclude"} & set(job["strategy"]["matrix"]), name
    tests = next(step for step in job["steps"] if step.get("name") == "Contract tests")
    assert tests["env"]["CONTRACT_PART"] == "${{ matrix.part }}" and "if" not in tests, name
    assert " -m pytest -q -rfEs tests/contract " in tests["run"], name      # the whole suite; the part chooses from it


def test_the_parts_together_run_every_test_of_the_suite_once():
    """As pytest collects them: what a job runs, not what the list says."""
    def collected(part: str) -> list[str]:
        done = _pytest(ROOT, part, "--collect-only")
        assert done.returncode == 0, done.stdout[-2000:] + done.stderr[-2000:]
        return [line for line in done.stdout.splitlines() if "::" in line]

    whole = collected("")
    assert len(whole) > 100
    assert sorted(line for part in _parts() for line in collected(part)) == sorted(whole)


@pytest.mark.parametrize("parts, part, code, says", [
    ({"a": ["test_a.py"], "b": ["test_b.py"]}, "a", 0, "1 skipped, 1 deselected"),
    ({"a": ["test_a.py"], "b": ["test_b.py"]}, "", 0, "2 skipped"),
    ({"a": ["test_a.py"], "b": []}, "a", 2, "test_b.py is in no part"),
    ({"a": ["test_a.py", "test_b.py"], "b": ["test_b.py"]}, "a", 2, "test_b.py is listed twice"),
    ({"a": ["test_a.py", "test_gone.py"], "b": ["test_b.py"]}, "a", 2, "test_gone.py is listed and not there"),
    ({"a": ["test_a.py"], "b": ["test_b.py"]}, "c", 2, "CONTRACT_PART=c is none of a, b"),
])
def test_a_part_does_not_run_while_a_file_is_in_none_or_in_two(tmp_path, parts, part, code, says):
    folder = tmp_path / "tests" / "contract"
    folder.mkdir(parents=True)
    (tmp_path / "pytest.ini").write_text("[pytest]\n", encoding="utf-8")
    (folder / "conftest.py").write_bytes((CONTRACT / "conftest.py").read_bytes())
    (folder / "parts.json").write_text(json.dumps(parts), encoding="utf-8")
    for name in ("test_a.py", "test_b.py"):
        (folder / name).write_text("def test_it():\n    pass\n", encoding="utf-8")
    done = _pytest(tmp_path, part)
    assert done.returncode == code and says in done.stdout + done.stderr, done.stdout + done.stderr
