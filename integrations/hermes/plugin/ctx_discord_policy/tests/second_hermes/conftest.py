"""The broker's tests against a real Hermes: a source checkout named by ``HERMES_SRC``, run with an interpreter that has
its dependencies, as in ``tests/contract``. A folder of its own because it takes minutes (a second Hermes starts about
ten times) and has a job of its own in CI. Without ``HERMES_SRC`` every test here is skipped."""

from __future__ import annotations

import os
from pathlib import Path

import pytest

HERE = Path(__file__).resolve().parent
HERMES_SRC = os.environ.get("HERMES_SRC", "").strip()


def pytest_collection_modifyitems(config, items):
    if HERMES_SRC:
        return
    if os.environ.get("DSP_CONTRACT_REQUIRED") == "1":
        pytest.exit("DSP_CONTRACT_REQUIRED=1 but HERMES_SRC is not set: these tests would be skipped", returncode=2)
    for item in items:
        if HERE in Path(str(item.fspath)).resolve().parents:
            item.add_marker(pytest.mark.skip(reason="needs HERMES_SRC (a Hermes source checkout)"))


@pytest.fixture(scope="session")
def source() -> Path:
    src = Path(HERMES_SRC).resolve()
    if not (src / "hermes_cli").is_dir():
        pytest.fail(f"HERMES_SRC={src} is not a Hermes checkout")
    return src
