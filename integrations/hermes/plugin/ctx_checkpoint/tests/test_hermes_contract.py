"""What this plugin takes from Hermes is there, under the names and with the parameters it uses (GottZ/ctx#579).

Most of it is not Hermes' plugin interface, and the plugin reads it behind ``try``: without it a session keeps
running on a fallback, so a name Hermes moved or renamed shows in no other test and in no error (up to 0.20.0
the connection identity was missing on Hermes 0.23.6 and 1.0.0, and nothing said so). Here it is red. The pull
request workflow runs this against its pinned Hermes and a release, the daily one
(``.github/workflows/hermes-ctx-checkpoint-upstream.yml``) against Hermes ``main`` and the latest release.
Behaviour of Hermes the plugin relies on has tests of its own that go through Hermes' code
(``test_host_call_mcp.py``, ``test_prepared_compaction.py``, the lineage tests of
``memory/tests/test_p5_digests.py``)."""

from __future__ import annotations

import ast
import importlib
import importlib.util
import inspect
import sys
from pathlib import Path

import pytest
from fakes import access_host as ah

PLUGIN_DIR = ah.PLUGIN_DIR
_PKG = ah.load_plugin("ctx_checkpoint_hermes_contract")
_cp = ah.plugin_module(_PKG, "memory.checkpoint")


def _imports_of_hermes() -> dict[tuple[str, tuple[str, ...]], list[str]]:
    """``{(name, the modules it is looked for in, in order): where}`` of every import of another package in
    the plugin's own code. Imports of one name in one function are alternatives (a ``try`` per place Hermes
    has kept it in)."""
    found: dict[tuple[str, str, str], list[str]] = {}

    def visit(node: ast.AST, file: str, scope: str) -> None:
        for child in ast.iter_child_nodes(node):
            inner = scope
            if isinstance(child, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
                inner = f"{scope}{child.name}."
            pairs: list[tuple[str, str]] = []
            if isinstance(child, ast.ImportFrom) and not child.level:
                pairs = [(alias.name, str(child.module)) for alias in child.names]
            elif isinstance(child, ast.Import):
                pairs = [("", alias.name) for alias in child.names]
            for name, module in pairs:
                if module.partition(".")[0] not in sys.stdlib_module_names:
                    found.setdefault((file, inner, name), []).append(module)
            visit(child, file, inner)

    for path in sorted(PLUGIN_DIR.rglob("*.py")):
        file = path.relative_to(PLUGIN_DIR)
        if "tests" not in file.parts:
            visit(ast.parse(path.read_text(encoding="utf-8")), str(file), "")
    out: dict[tuple[str, tuple[str, ...]], list[str]] = {}
    for (file, scope, name), modules in found.items():
        out.setdefault((name, tuple(modules)), []).append(f"{file}:{scope.rstrip('.') or 'module'}")
    return out


IMPORTS = _imports_of_hermes()


def _provides(module: str, name: str) -> bool:
    try:
        loaded = importlib.import_module(module)
    except ImportError:
        return False
    if not name or hasattr(loaded, name):
        return True
    return hasattr(loaded, "__path__") and importlib.util.find_spec(f"{module}.{name}") is not None


def test_the_sweep_sees_the_imports_of_the_plugin():
    """Guard: an import behind three alternatives, one in a function and one at the top of a module."""
    names = {name: modules for name, modules in IMPORTS}
    assert len(names["_connection_identity"]) == 3 and "load_config" in names and "MemoryProvider" in names


def test_a_name_that_is_gone_is_seen_in_a_module_and_in_a_package():
    assert not _provides("hermes_constants", "no_such_name") and not _provides("agent", "no_such_name")
    assert not _provides("no_such_module", "anything") and _provides("agent", "memory_provider")


@pytest.mark.parametrize(
    ("name", "modules"), sorted(IMPORTS), ids=lambda value: value if isinstance(value, str) else ""
)
def test_hermes_has_every_name_the_plugin_imports(name, modules):
    where = ", ".join(IMPORTS[(name, modules)])
    assert any(_provides(module, name) for module in modules), (
        f"{name or 'the module'} is in none of {', '.join(modules)} any more; {where} runs on its fallback"
    )


def _parameters(module: str, name: str) -> set[str]:
    return set(inspect.signature(getattr(importlib.import_module(module), name)).parameters)


@pytest.mark.parametrize(
    ("module", "name", "used"),
    [
        ("agent.redact", "redact_sensitive_text", {"force", "redact_url_credentials"}),
        ("hermes_cli.config", "save_config", {"merge_existing", "preserve_keys"}),
        ("hermes_cli.mcp_config", "_probe_single_server", {"connect_timeout"}),
    ],
)
def test_the_functions_take_the_parameters_the_plugin_passes(module, name, used):
    assert used <= _parameters(module, name)


def test_the_plugin_reads_hermes_checkpoint_contract_and_its_compaction_wait():
    """The two values of the compaction the plugin looks up by name: the version of the checkpoint contract
    (else it assumes v2) and how long Hermes waits for a compaction (else it plans without that bound)."""
    contract = importlib.import_module(_cp._HOST_CONTRACT_MODULE)
    assert isinstance(getattr(contract, _cp._HOST_CONTRACT_CONSTANT, None), int)
    wait = getattr(importlib.import_module(_cp._HOST_FEATURE_MODULE), _cp.HOST_WAIT_FUNCTION, None)
    assert callable(wait) and float(wait()[0]) >= 0
    assert _cp.host_compaction_wait_s() is not None


def test_hermes_hands_a_memory_provider_the_calls_the_plugin_overrides():
    """Every public hook the provider overrides is one Hermes' ``MemoryProvider`` has, or one its setup looks
    for on the instance (``hermes_cli/memory_setup.py``): an override of a hook Hermes renamed is never
    called."""
    from agent.memory_provider import MemoryProvider
    from hermes_cli import memory_setup

    ours = {
        name
        for cls in _PKG.CtxCheckpointMemoryProvider.__mro__
        if cls.__module__.startswith(_PKG.__name__)
        for name in vars(cls)
        if not name.startswith("_")
    }
    own = {"memory_enabled", "transport"}  # read by the plugin itself only
    looked_for = {
        name for name in ("post_setup", "get_status_config") if f'"{name}"' in inspect.getsource(memory_setup)
    }
    assert ours - own <= set(dir(MemoryProvider)) | looked_for, sorted(ours - own - set(dir(MemoryProvider)))


def test_the_compaction_texts_hermes_writes_are_known_as_such():
    """What Hermes itself puts into a conversation at a compaction is no direct transcript: the plugin tells
    it by its first words and by the metadata key of a summary, copied from Hermes."""
    from agent import context_compressor as compressor
    from tools.todo_tool import TODO_INJECTION_HEADER

    config = ah.plugin_module(_PKG, "memory.config")
    assert compressor.COMPRESSED_SUMMARY_METADATA_KEY == config.COMPRESSED_SUMMARY_KEY
    merged = f"{compressor._MERGED_PRIOR_CONTEXT_HEADER}\n\nold\n\n{compressor._MERGED_SUMMARY_DELIMITER}\n\n"
    for text in (compressor.SUMMARY_PREFIX, TODO_INJECTION_HEADER, merged + compressor.SUMMARY_PREFIX):
        message = {"role": "assistant", "content": f"{text} words of the summary"}
        assert _cp.render_direct_evidence([message]) == "", text[:60]
    assert _cp.render_direct_evidence([{"role": "assistant", "content": "a direct answer"}])


def test_the_contract_runs_on_the_hermes_it_is_meant_to(record_property):
    """Which Hermes this was: the workflow's summary and a red run name it."""
    import agent.memory_provider as provider

    source = Path(provider.__file__).resolve().parents[1]
    record_property("hermes", str(source))
    assert (source / "hermes_cli").is_dir()
