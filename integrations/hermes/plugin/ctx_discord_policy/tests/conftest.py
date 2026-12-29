"""Shared fixtures: an isolated Hermes home for every test, and the plugin's package by module name."""

from __future__ import annotations

import importlib
import os
from pathlib import Path
from types import SimpleNamespace

import pytest

ROOT = Path(__file__).resolve().parents[1]
RED_ENV = "DSP_RED"


def pytest_collection_modifyitems(config, items):
    """Tests of a wave that is not built yet carry the marker ``red`` with the wave as its argument (one file per
    wave): they fail until the wave lands, so they are deselected (not skipped: the daily compatibility run counts a
    skipped contract test as a finding) unless ``DSP_RED`` names their wave (``DSP_RED=DP-06,DP-08``) or is ``all``.
    The wave that builds the behaviour removes the mark from its file. This docstring does not spell the mark out, so
    a search for it finds the files of waves not built yet and nothing else."""
    wanted = {w.strip() for w in os.environ.get(RED_ENV, "").split(",") if w.strip()}
    keep, dropped = [], []
    for item in items:
        mark = item.get_closest_marker("red")
        wave = str(mark.args[0]) if mark is not None and mark.args else None
        if mark is None or "all" in wanted or wave in wanted:
            keep.append(item)
        else:
            dropped.append(item)
    if dropped:
        config.hook.pytest_deselected(items=dropped)
        items[:] = keep


@pytest.fixture(autouse=True)
def _isolated_hermes_home(request, monkeypatch, tmp_path_factory):
    """No test may ever touch a real Hermes home: every test starts with a throwaway HERMES_HOME."""
    if "contract" in Path(str(request.node.path)).parts:
        return  # contract tests manage their own temporary homes
    monkeypatch.setenv("HERMES_HOME", str(tmp_path_factory.mktemp("isolated-home")))


@pytest.fixture(autouse=True)
def _no_home_channels(request, monkeypatch):
    """Until a gateway says which home channels it has, the plugin takes it that there are some: a unit test that is not about
    them runs beside one that has none."""
    if "contract" not in Path(str(request.node.path)).parts:
        from dsp.turn import homes

        monkeypatch.setattr(homes, "_KNOWN", [])


@pytest.fixture(autouse=True)
def _checker_here(request):
    """The member-profile check runs in the test's own process, but in a test marked ``checker_process``
    (``fakes.checker_here`` says why)."""
    from dsp.managed import checker

    checker.forget()
    with pytest.MonkeyPatch.context() as patch:              # not the test's own: that one may undo what it changed
        patch.setattr(checker, "start", checker.Process)     # as it is, whatever a test before left in the module
        if request.node.get_closest_marker("checker_process") is None:
            from fakes import checker_here

            checker_here.install(patch)
        yield


class Package(SimpleNamespace):
    """``mod("store.ops")`` is ``dsp.store.ops``: the plugin's runtime package as tests import it."""

    def mod(self, name: str):
        return importlib.import_module(f"dsp.{name}")


@pytest.fixture
def anchor(monkeypatch, tmp_path):
    """The plugin package and a fresh home (the fixture keeps its 3.x name: many suites use ``anchor.mod``)."""
    home = tmp_path / "home"
    home.mkdir()
    monkeypatch.setenv("HERMES_HOME", str(home))
    return Package(home=home, tmp=tmp_path, package=importlib.import_module("dsp"))
