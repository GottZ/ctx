"""Contract-test harness: run against a real Hermes source checkout.

Set ``HERMES_SRC`` to the checkout (and run with an interpreter that has Hermes' dependencies, including
discord.py). ``HERMES_REF`` names the ref in reports (default: the checkout's directory name);
``CONTRACT_OUT`` is where JSON reports go (default: ``contract-out/`` in the repo). Without ``HERMES_SRC``
every test in this directory is skipped.

The suite takes longer than one CI job should, so CI runs it in parts, a job each: ``parts.json`` lists the test
files of every part, and ``CONTRACT_PART`` names the one to run (without it: all of them). A test file that is in no
part, or in two, ends every such run before its first test.
"""

from __future__ import annotations

import json
import os
import sys
from pathlib import Path
from types import ModuleType

import pytest

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
HERMES_SRC = os.environ.get("HERMES_SRC", "").strip()
PARTS = HERE / "parts.json"
PART_ENV = "CONTRACT_PART"


def _here(item) -> bool:
    return HERE in Path(str(item.fspath)).resolve().parents


def _files_of(part: str, patterns: list[str]) -> set[str]:
    """The test files of ``part``. While a file is in no part or in two, there is no run: it would run nowhere, or
    twice."""
    parts = json.loads(PARTS.read_text(encoding="utf-8"))
    listed = [name for files in parts.values() for name in files]
    there = {path.relative_to(HERE).as_posix() for pattern in patterns for path in HERE.rglob(pattern)}
    wrong = [f"{name} is in no part" for name in sorted(there - set(listed))]
    wrong += [f"{name} is listed and not there" for name in sorted(set(listed) - there)]
    wrong += [f"{name} is listed twice" for name in sorted({name for name in listed if listed.count(name) > 1})]
    if part not in parts:
        wrong.append(f"{PART_ENV}={part} is none of {', '.join(parts)}")
    if wrong:
        pytest.exit(f"{PARTS.name}: " + "; ".join(wrong), returncode=2)
    return set(parts[part])


def _only_the_part(config, items) -> None:
    part = os.environ.get(PART_ENV, "").strip()
    if not part:
        return
    files = _files_of(part, config.getini("python_files"))
    keep, dropped = [], []
    for item in items:
        path = Path(str(item.fspath)).resolve()
        (dropped if _here(item) and path.relative_to(HERE).as_posix() not in files else keep).append(item)
    if dropped:
        config.hook.pytest_deselected(items=dropped)
        items[:] = keep


def pytest_collection_modifyitems(config, items):
    _only_the_part(config, items)
    if HERMES_SRC:
        return
    if os.environ.get("DSP_CONTRACT_REQUIRED") == "1":
        pytest.exit("DSP_CONTRACT_REQUIRED=1 but HERMES_SRC is not set: contract tests would be skipped",
                    returncode=2)
    skip = pytest.mark.skip(reason="contract tests need HERMES_SRC (a Hermes source checkout)")
    for item in items:
        if _here(item):
            item.add_marker(skip)


class HermesCheckout:
    def __init__(self, src: Path, ref: str, out: Path, sha: str) -> None:
        self.src = src
        self.ref = ref
        self.out = out
        self.sha = sha

    def write_report(self, name: str, payload: object) -> Path:
        self.out.mkdir(parents=True, exist_ok=True)
        path = self.out / f"{name}-{self.ref.replace('/', '_')}.json"
        if isinstance(payload, dict):
            payload = {"hermes_ref": self.ref, "hermes_sha": self.sha, **payload}
        path.write_text(json.dumps(payload, indent=2, sort_keys=True, default=str) + "\n", encoding="utf-8")
        return path


@pytest.fixture(scope="session")
def hermes(tmp_path_factory) -> HermesCheckout:
    src = Path(HERMES_SRC).resolve()
    if not (src / "hermes_cli").is_dir():
        pytest.fail(f"HERMES_SRC={src} is not a Hermes checkout")
    home = tmp_path_factory.mktemp("hermes-home")
    os.environ["HERMES_HOME"] = str(home)
    os.environ.pop("HERMES_SAFE_MODE", None)
    if str(src) not in sys.path:
        sys.path.insert(0, str(src))
    ref = os.environ.get("HERMES_REF", "").strip() or src.name
    out = Path(os.environ.get("CONTRACT_OUT", "").strip() or REPO / "contract-out")
    sha = os.environ.get("HERMES_SHA", "").strip() or "unknown"
    checkout = HermesCheckout(src, ref, out, sha)
    checkout.write_report("contract", {"plugin": "ctx_discord_policy"})   # the daily report reads the sha here
    return checkout


@pytest.fixture(autouse=True)
def _hermes_reaper_rests():
    """Hermes' server for its clients (``tui_gateway.server``) starts a thread when it is imported, by whichever test of this
    process, that lives as long as the process. Every five minutes it looks for idle sessions and reads the configuration of
    the Hermes home the environment names, which by then is another test's, and Hermes keeps a copy of a file it reads
    (``backups/config/config.yaml.good.<time>``). A test that compares a home before and after saw that copy as its own
    (root's CI, 2026-12-27). The gateway of a test here has no such sessions: the thread finds nothing to do."""
    server = sys.modules.get("tui_gateway.server")
    if server is not None:
        server._reap_idle_sessions = lambda: None


def forget_the_plugin() -> None:
    """Its modules go, and the timers they started with them: one that goes on imports the plugin again at its next check."""
    withdraw = sys.modules.get("dsp.managed.withdraw")
    for root in list(getattr(withdraw, "_TIMERS", ())):
        withdraw.stop(Path(root))
    for name in [name for name in sys.modules if name == "dsp" or name.startswith("dsp.")]:
        sys.modules.pop(name, None)


@pytest.fixture(scope="module", autouse=True)
def _the_plugins_modules_come_back():
    """The tests here forget the plugin's modules and import them again; a test module collected before (the unit suite, in a
    run over both) holds the first ones and gets them back."""
    def ours() -> dict:
        return {name: module for name, module in sys.modules.items() if name == "dsp" or name.startswith("dsp.")}

    before = ours()
    yield
    forget_the_plugin()
    sys.modules.update(before)
    for name, module in before.items():         # a package keeps what was imported of it since: that would be a second copy
        for attribute, value in list(vars(module).items()):
            if isinstance(value, ModuleType) and value.__name__ == f"{name}.{attribute}" and value.__name__ not in before:
                delattr(module, attribute)
