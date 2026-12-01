"""Shared fixtures: an isolated Hermes home for every test, and the plugin's package by module name."""

from __future__ import annotations

import importlib
from pathlib import Path
from types import SimpleNamespace

import pytest

ROOT = Path(__file__).resolve().parents[1]


@pytest.fixture(autouse=True)
def _isolated_hermes_home(request, monkeypatch, tmp_path_factory):
    """No test may ever touch a real Hermes home: every test starts with a throwaway HERMES_HOME."""
    if "contract" in Path(str(request.node.path)).parts:
        return  # contract tests manage their own temporary homes
    monkeypatch.setenv("HERMES_HOME", str(tmp_path_factory.mktemp("isolated-home")))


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
