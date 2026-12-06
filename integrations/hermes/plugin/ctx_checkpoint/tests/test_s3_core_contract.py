"""S3 (b), design 02 §7.1: ctx_checkpoint against Hermes with access groups (the core PR), through
Hermes' own entry points, each scenario in a process of its own (``tests/s3_core_child.py``): Hermes
binds its plugin registry, field registry and hook table at import.

Runs only when ``CTX_S3_HERMES_SRC`` names a Hermes tree with ``gateway/access_groups.py`` (the core
PR's branch ``feat/access-groups``); the interpreter of this run must carry that tree's dependencies.
The umbrella suite of the workflow runs a pinned Hermes without access groups and skips this module.

    CTX_S3_HERMES_SRC=/path/to/hermes-agent python -m pytest tests/test_s3_core_contract.py

What each test pins, against the draft's contract and hypotheses: the fields and hook register from
each served profile (V3, V4, V8); a member turn is admitted by the core's baseline check, its hook is
asked with ``restricted`` in the serving profile's secret scope and its text joins the group's prompt
(V4, H-3); ``initialize`` gets all five access values, ``false`` and ``{}`` included (V5, VB-2); the
hook's budget ends before the core's timeout and a failure is asked again (D2, D3); ``/background``,
the memory manager's worker and a ``delegate_task`` child see the group (V6a, H-2, VB-3); a CLI
session binds no ``HERMES_SESSION_PLATFORM``; R7 admits the restricted profile exactly when the group
carries the fields; the provider is available without a default key under ``ungoverned: off|local``
(H-1).
"""

from __future__ import annotations

import json
import os
import subprocess
import sys
from pathlib import Path
from typing import Any

import pytest

SRC = os.environ.get("CTX_S3_HERMES_SRC", "")
if not SRC or not (Path(SRC) / "gateway" / "access_groups.py").is_file():
    pytest.skip("CTX_S3_HERMES_SRC names no Hermes tree with access groups", allow_module_level=True)

CHILD = Path(__file__).resolve().parent / "s3_core_child.py"
GUILD = "100000000000000001"
K, M_SCOPE = "t:d1-k", "t:d1-members"
KEY_VAR = f"CTX_KEY_{GUILD}_MEMBERS"
HEADING = "## Knowledge for this conversation (ctx)"
FIELDS = {
    "base_blocks",
    "base_max_chars",
    "base_rev",
    "base_url",
    "capture",
    "enabled",
    "key",
    "read",
    "recall",
    "store",
    "tenant",
    "write",
}
ACCESS_KEYS = ("scope_id", "access_group", "access_group_restricted", "access_fields", "restricted_profile")
_RESULTS: dict[str, tuple[dict[str, Any], str]] = {}


def _run(scenario: str, tmp_path_factory: pytest.TempPathFactory) -> tuple[dict[str, Any], str]:
    """The child's JSON summary and its whole output, one process per scenario (cached per run)."""
    if scenario not in _RESULTS:
        root = tmp_path_factory.mktemp(f"s3-{scenario}")
        (root / ".hermes").mkdir()
        (root / "tmp").mkdir()
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "HOME": str(root),
            "HERMES_HOME": str(root / ".hermes"),
            "TMPDIR": str(root / "tmp"),
            "PYTHONPATH": SRC,
            "PYTHONDONTWRITEBYTECODE": "1",
            "LANG": "C.UTF-8",
        }
        done = subprocess.run(  # noqa: S603 - our own interpreter and our own child script
            [sys.executable, "-B", str(CHILD), scenario, str(root)],
            env=env,
            capture_output=True,
            text=True,
            timeout=300,
            check=False,
        )
        output = done.stdout + done.stderr
        assert done.returncode == 0, f"child {scenario} failed (rc {done.returncode}):\n{output[-4000:]}"
        summary = json.loads(done.stdout.strip().splitlines()[-1])
        assert summary["scenario"] == scenario
        _RESULTS[scenario] = (summary["result"], output)
    return _RESULTS[scenario]


def _access(init: dict[str, Any]) -> dict[str, Any]:
    return {key: init[key] for key in ACCESS_KEYS}


def test_discovery_registers_fields_and_hook_in_every_served_profile(tmp_path_factory):
    result, _ = _run("load", tmp_path_factory)
    assert result["access_supported"] is True  # V8 on the public class
    assert set(result["schema"]) == FIELDS  # V3, the twelve fields
    assert result["holders"] == [".hermes", "members"]  # registered from each profile's home
    assert result["hooks"] == {
        "default": ["on_access_group_fields@memory"],
        "members": ["on_access_group_fields@memory"],
    }


def test_a_member_turn_gets_the_base_blocks_from_the_serving_profiles_key(tmp_path_factory):
    result, _ = _run("gateway", tmp_path_factory)
    member = result["member"]
    assert member["admitted"] is True and member["source_profile"] == "members"  # R1–R8 passed, R7 included
    assert member["core_access"]["group"] == "members" and member["core_access"]["restricted"] is True
    [call] = member["hook_calls"]
    assert (call["restricted"], call["profile"], call["group"], call["fields"]) == (
        True,
        "members",
        "members",
        ["ctx_checkpoint"],
    )
    assert call["answered"] is True
    prompt = call["prompt"]
    assert prompt.startswith(HEADING) and "Be kind to each other." in prompt
    assert "bravo-foreign-text" not in prompt and "said by a member" not in prompt  # other server, own write scope
    assert member["pinned"] == [f"channel rules\n\nBe brief.\n\n{prompt}"]
    # H-3: the default profile's .env holds another key under the same name; only the member key reached ctx.
    assert member["requests"]["keys"] == ["member"]
    [status] = member["status"]
    assert status["state"] == "bound" and status["base"]["members"]["state"] == "delivered"
    assert status["base"]["members"]["loaded"] == 1 and len(status["base"]["members"]["skipped"]) == 2


def test_initialize_gets_the_five_access_values_of_the_member_turn(tmp_path_factory):
    result, _ = _run("gateway", tmp_path_factory)
    [init] = result["member"]["inits"]
    access = _access(init)
    assert access["scope_id"] == GUILD and access["access_group"] == "members"
    assert access["access_group_restricted"] is True and access["restricted_profile"] is True
    assert access["access_fields"]["key"] == KEY_VAR and access["access_fields"]["read"] == [K]
    assert access["access_fields"]["write"] == M_SCOPE
    [decision] = init["decisions"]
    assert (decision["kind"], decision["strict"], decision["group"]) == ("group", True, "members")


def test_false_and_empty_access_values_reach_initialize(tmp_path_factory):
    """VB-2: an unrestricted group without ctx fields and a CLI build pass ``False``/``{}``/``None``."""
    result, _ = _run("gateway", tmp_path_factory)
    operator = result["operator"]
    [init] = operator["inits"]
    assert _access(init) == {
        "scope_id": GUILD,
        "access_group": "operators",
        "access_group_restricted": False,
        "access_fields": {},
        "restricted_profile": False,
    }
    assert init["decisions"][0]["kind"] == "off"  # row 3: governed_unbound off
    [call] = operator["hook_calls"]
    assert call["restricted"] is False and call["prompt"] is None
    assert operator["pinned"] == ["channel rules"]
    [cli] = result["cli"]["inits"]
    assert _access(cli) == {
        "scope_id": None,
        "access_group": None,
        "access_group_restricted": False,
        "access_fields": {},
        "restricted_profile": False,
    }


def test_the_hooks_budget_ends_before_the_core_timeout_and_a_failure_is_asked_again(tmp_path_factory):
    """D2/D3: ctx hangs (whoami 20 s), plugins.hook_callback_timeout 3 s: the plugin gives up at half of it,
    the core keeps the group's prompt, logs no timeout and asks the next session again."""
    result, output = _run("timeout", tmp_path_factory)
    first, second = result["hook_calls"]
    assert first["answered"] is False and 1.3 <= first["seconds"] < 2.9
    assert result["turn1"]["pinned"] == ["channel rules\n\nBe brief."] and result["turn1"]["seconds"] < 3.0
    assert second["answered"] is False  # asked again: a raise is not cached and not backed off
    assert result["turn2"]["pinned"] == ["channel rules\n\nBe brief."]
    assert "timed out after" not in output and "skipped after a recent timeout" not in output
    assert result["status"][0]["base"]["members"]["state"].startswith("unavailable")


def test_background_and_the_memory_worker_see_the_group(tmp_path_factory):
    """H-2/VB-3 for ``/background``: its agent is built with the group's values, and current_access() holds
    in its run thread and in the memory manager's background worker (queue_prefetch)."""
    result, _ = _run("background", tmp_path_factory)
    assert result["admitted"] is True
    [init] = result["inits"]
    assert init["access_group"] == "members" and init["restricted_profile"] is True
    assert init["decisions"][0]["kind"] == "group"
    [run] = result["run_thread"]
    [worker] = result["worker"]
    assert run["plugin_current_access"]["group"] == "members"
    assert worker["thread"].startswith("mem-sync") and worker["plugin_current_access"]["group"] == "members"
    assert any("done" in sent for sent in result["sent"])


def test_a_delegate_child_of_a_member_turn_binds_the_group(tmp_path_factory):
    result, _ = _run("delegate", tmp_path_factory)
    fork = result["gateway_fork"]
    [init] = fork["inits"]
    assert (init["platform"], init["agent_context"]) == ("subagent", "subagent")
    assert init["access_group"] == "members" and init["restricted_profile"] is True
    assert (init["decisions"][0]["kind"], init["decisions"][0]["platform"]) == ("group", "discord")
    assert fork["parent_platform"] == "discord" and fork["plugin_current_access"]["group"] == "members"


def test_a_cli_session_binds_no_session_platform(tmp_path_factory):
    """The measured state (P-B's open hypothesis): Hermes binds no HERMES_SESSION_PLATFORM in a CLI session,
    so the plugin cannot tell a CLI fork's parent from its session variables; the CLI parent itself binds
    the profile under ``ungoverned: local``."""
    result, _ = _run("delegate", tmp_path_factory)
    fork = result["cli_fork_local"]
    assert fork["parent_platform"] is None and fork["env_has_session_platform"] is False
    assert fork["plugin_current_access"] is None
    assert result["cli_parent_inits_local"][0]["decisions"][0]["kind"] == "profile"


def test_a_delegate_child_of_a_cli_session_keeps_the_profile_under_local(tmp_path_factory):
    """The promise of ``ungoverned: local`` (design 02 §3.2: forks only when their parent session was local):
    the child of a local CLI session is local too (S3-B1). The sign is the agent whose turn builds the child
    (``agent.subagent_lifecycle``), proven by the child's ``parent_session_id``; the same child built outside
    the parent's turn has no proven parent and stays off."""
    result, _ = _run("delegate", tmp_path_factory)
    [init] = result["cli_fork_local"]["inits"]
    assert init["platform"] == "subagent"
    assert init["decisions"][0]["kind"] == "profile", init["decisions"][0]
    [outside] = result["cli_fork_local_outside_turn"]["inits"]
    assert outside["decisions"][0]["kind"] == "off", outside["decisions"][0]


def test_r7_admits_the_restricted_profile_exactly_when_the_group_carries_the_fields(tmp_path_factory):
    result, _ = _run("r7", tmp_path_factory)
    assert result["fields"] == {"ok": True, "findings": []}
    assert result["enabled_false"] == {"ok": True, "findings": []}
    assert result["none"] == {"ok": False, "findings": ["R7 members fields.ctx_checkpoint: not set"]}
    assert "fields.ctx_checkpoint.enabled" in result["wrong_type"]["parse_error"]


def test_the_provider_is_available_without_a_default_key_under_off_and_local(tmp_path_factory):
    """H-1: no CTX_KEY/CTX_API_KEY and no MCP entry in the restricted profile."""
    result, _ = _run("available", tmp_path_factory)
    for mode in ("off", "local"):
        assert result[mode]["provider_kept"] is True
        [init] = result[mode]["inits"]
        assert init["restricted_profile"] is True and init["decisions"][0]["kind"] == "off"  # row 5
    assert result["profile"]["provider_kept"] is False
