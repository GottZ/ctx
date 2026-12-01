"""``plugins.isolation: host`` as this Hermes handles it.

Under host isolation Hermes loads third-party plugins in a plugin host process and skips
``register_cli_command`` there, so ``hermes ctx-discord-policy`` does not exist (the README says so; the
protection is unaffected: it is Hermes' own configuration). Should a Hermes ever wire plugin commands from the
host, this test fails and the README needs updating.
"""

from __future__ import annotations


def test_host_isolation_runs_plugins_in_the_host_and_skips_their_cli_commands(hermes, tmp_path):
    from fakes.hermes_homes import install_plugin
    from hermes_cli.plugin_isolation import HOST_SKIPPED_CTX_METHODS
    from hermes_cli.plugins import get_plugin_manager
    from hermes_cli.plugins_discovery import collect_directory_manifests
    from hermes_constants import reset_hermes_home_override, set_hermes_home_override

    assert "register_cli_command" in HOST_SKIPPED_CTX_METHODS
    home = tmp_path / "isolated"
    install_plugin(home / "plugins" / "ctx_discord_policy")
    (home / "config.yaml").write_text("plugins:\n  enabled: [ctx_discord_policy]\n  isolation: host\n",
                                      encoding="utf-8")
    token = set_hermes_home_override(str(home))
    try:
        manifest = next(m for m in collect_directory_manifests() if m.name == "ctx_discord_policy")
        assert get_plugin_manager()._runs_in_plugin_host(manifest)
    finally:
        reset_hermes_home_override(token)
