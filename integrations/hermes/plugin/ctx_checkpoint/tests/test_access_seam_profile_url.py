"""Seam P-C/P-D: the ctx server of a group that names no ``base_url`` is the profile's, resolved by one
function for the group binding (``initialize``) and the base-block hook (``config.profile_base_url``).
Before, each had its own order of the same sources; a ``rest_base_url`` of blanks made the binding take
the MCP entry's origin and the hook ``ctx.json``'s URL, so the two could prove one group against two
ctx servers. The one function follows the profile's own REST connection (``resolve_base_url`` over
``ctx.json`` under the ``memory.ctx_checkpoint`` overlay), then the MCP entry's origin."""

from __future__ import annotations

import json

import pytest
from fakes import access_host as ah

_PKG = ah.load_plugin("ctx_checkpoint_access_seam_profile_url")
_cfg = ah.plugin_module(_PKG, "memory.config")
_bb = ah.plugin_module(_PKG, "memory.base_blocks")
_prov = ah.plugin_module(_PKG, "memory.provider")
Provider = _PKG.CtxCheckpointMemoryProvider

MCP = "mcp_servers:\n  ctx:\n    url: https://mcp.example:8443/mcp\n"


def _home(tmp_path, monkeypatch, *, config="", ctx_json=None, secrets=None):
    home = tmp_path / "profiles" / "members"
    home.mkdir(parents=True)
    (home / "config.yaml").write_text(config or "{}\n", encoding="utf-8")
    if ctx_json is not None:
        (home / "ctx.json").write_text(json.dumps({"ctx_base_url": ctx_json}), encoding="utf-8")
    monkeypatch.setenv("HERMES_HOME", str(home))
    ah.install(monkeypatch, v8=True, secrets=secrets or {})
    return home


def _binding_url(home, provider_class=Provider):
    """The URL the group binding of ``initialize`` takes for a group without ``base_url``."""
    provider = provider_class(config=None) if provider_class is Provider else provider_class()
    provider._hermes_home = str(home)
    provider._config = provider._load_config(str(home))
    return provider._group_base_url()


CASES = [
    pytest.param(
        "memory:\n  ctx_checkpoint:\n    rest_base_url: https://rest.example/\n" + MCP,
        "https://json.example",
        {"CTX_BASE_URL": "https://env.example/"},
        "https://env.example",
        id="the profile's CTX_BASE_URL",
    ),
    pytest.param(
        "memory:\n  ctx_checkpoint:\n    rest_base_url: https://rest.example/\n" + MCP,
        "https://json.example",
        {},
        "https://rest.example",
        id="rest_base_url over ctx.json",
    ),
    pytest.param(MCP, "https://json.example/", {}, "https://json.example", id="ctx.json"),
    pytest.param(MCP, None, {}, "https://mcp.example:8443", id="the MCP entry's origin"),
    pytest.param(
        "memory:\n  ctx_checkpoint:\n    mcp_server: myctx\nmcp_servers:\n  myctx:\n    url: https://named.example/mcp\n"
        "  ctx:\n    url: https://other.example/mcp\n",
        None,
        {},
        "https://named.example",
        id="the entry mcp_server names",
    ),
    pytest.param(
        "memory:\n  ctx_checkpoint:\n    rest_base_url: '   '\n" + MCP,
        "https://json.example",
        {},
        "https://mcp.example:8443",
        id="rest_base_url of blanks covers ctx.json as for the profile's own connection",
    ),
    pytest.param(
        "memory:\n  ctx_checkpoint:\n    ctx_base_url: https://section.example/\n" + MCP,
        "https://json.example",
        {},
        "https://section.example",
        id="the section's ctx_base_url over ctx.json as for the profile's own connection",
    ),
    pytest.param("mcp_servers:\n  ctx:\n    command: ctx-mcp\n", None, {}, "", id="no URL anywhere"),
]


@pytest.mark.parametrize(("config", "ctx_json", "secrets", "expected"), CASES)
def test_binding_and_hook_take_the_same_profile_url(tmp_path, monkeypatch, config, ctx_json, secrets, expected):
    home = _home(tmp_path, monkeypatch, config=config, ctx_json=ctx_json, secrets=secrets)
    assert _binding_url(home) == expected
    assert _bb._profile_base_url(str(home)) == expected


def test_binding_and_hook_resolve_through_one_function(tmp_path, monkeypatch):
    home = _home(tmp_path, monkeypatch, config=MCP, ctx_json="https://json.example")
    seen = []

    def one(hermes_home, section=None, servers=None):
        seen.append(hermes_home)
        return "https://one.example"

    monkeypatch.setattr(_cfg, "profile_base_url", one, raising=False)
    assert _binding_url(home) == "https://one.example"
    assert _bb._profile_base_url(str(home)) == "https://one.example"
    assert seen == [str(home), str(home)]


def test_the_engine_alone_reads_no_config_yaml_for_the_url(tmp_path, monkeypatch):
    """The engine (``memory/`` without the umbrella) never read config.yaml: its profile URL is the
    environment's, then ``ctx.json``'s, as before."""
    home = _home(
        tmp_path,
        monkeypatch,
        config="memory:\n  ctx_checkpoint:\n    rest_base_url: https://rest.example\n" + MCP,
        ctx_json="https://json.example/",
    )
    assert _binding_url(home, _prov.CtxMemoryProvider) == "https://json.example"
