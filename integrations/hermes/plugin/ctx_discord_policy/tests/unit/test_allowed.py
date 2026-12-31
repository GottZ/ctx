"""The member-profile allowlist (``dsp.managed.allowed``): classes, precedence, values, the operator's additions."""

from __future__ import annotations

import json
from pathlib import Path

import pytest

from dsp.managed import allowed
from dsp.managed.allowed import ALLOWED, LOCKED, REQUIRED, UNCLASSIFIED, Context, classify, findings

WS = "/srv/hermes/profiles/members/ctx_discord_policy/workspace"
CTX = Context(workspace=WS)


def base(*, hermes=None, **extra) -> dict:
    """The values the plugin writes, as ``required_values`` says (the same source ``member_wish`` uses): on a Hermes that has every
    setting it asks for, or on the one whose own defaults are ``hermes``."""
    config: dict = {}
    for dotted_key, value in allowed.required_values(WS, hermes).items():
        node = config
        parts = dotted_key.split(".")
        for part in parts[:-1]:
            node = node.setdefault(part, {})
        node[parts[-1]] = value
    for key, value in extra.items():
        if isinstance(value, dict) and isinstance(config.get(key), dict):
            config[key] = {**config[key], **value}
        else:
            config[key] = value
    return config


def paths(found) -> list[tuple[str, str]]:
    return [(f.path, f.kind) for f in found]


def test_the_prepared_configuration_has_no_finding():
    assert findings(base(), context=CTX) == [] == findings(base(hermes={}), context=CTX)
    assert findings(base(), context=Context(workspace=WS, defaults=None)) == []


def test_required_values_are_what_the_table_asks_for():
    values = allowed.required_values(WS)
    assert values == {"platform_toolsets.discord": ["ctx_discord_policy", "no_mcp"], "gateway.strict": True,
                      "gateway.trust_recent_files": False, "terminal.cwd": WS, "memory.memory_enabled": False,
                      "memory.user_profile_enabled": False, "display.credits_notices": False,
                      "plugins.auto_apply": False}
    values["platform_toolsets.discord"].append("x")                       # a copy, not the table's list
    assert allowed.required_values(WS)["platform_toolsets.discord"] == ["ctx_discord_policy", "no_mcp"]


@pytest.mark.parametrize("path, cls", [
    ("terminal.cwd", REQUIRED), ("memory.memory_enabled", REQUIRED), ("platform_toolsets.discord", REQUIRED),
    ("gateway.strict", REQUIRED), ("display.credits_notices", REQUIRED), ("display.show_cost", ALLOWED),
    ("agent.max_turns", ALLOWED), ("model.default", ALLOWED), ("model", ALLOWED), ("providers.x.base_url", ALLOWED),
    ("hooks.output_spill.enabled", ALLOWED), ("platform_toolsets.telegram", ALLOWED), ("personalities.pirate", ALLOWED),
    ("session_search.allow_cross_profile", REQUIRED), ("session_search", UNCLASSIFIED),
    ("auth.inherit_default_logins", REQUIRED), ("auth", ALLOWED), ("auth.adopt_external_logins", ALLOWED),
    ("browser.chromium_sandbox", UNCLASSIFIED), ("dashboard.hsts", ALLOWED), ("stt.local.model", ALLOWED),
    ("discord.allow_all_mentions_in_direct_sends", LOCKED),
    ("session_search.something_new", UNCLASSIFIED), ("agent.codex_websocket", ALLOWED),
    ("approvals.mode", ALLOWED), ("discord.require_mention", ALLOWED), ("context.engine", ALLOWED),
    ("hooks", LOCKED), ("hooks.pre_llm_call", LOCKED), ("hooks.output_spill.directory", LOCKED),
    ("hooks_auto_accept", LOCKED), ("gateway.proxy_url", LOCKED), ("gateway.platforms.discord.token", LOCKED),
    ("gateway.discord.enabled", LOCKED), ("platforms.telegram", LOCKED), ("secrets.onepassword", LOCKED),
    ("providers.x.key_cmd", LOCKED), ("model.codex_bin", LOCKED), ("plugins.host.launcher", LOCKED),
    ("plugins.entries.other.llm", LOCKED), ("skills.inline_shell", LOCKED), ("skills.config.x", LOCKED),
    ("plugins.mcp_tools", LOCKED), ("plugins.mcp_tools.worker.include", LOCKED),
    ("stt.providers.x", LOCKED), ("discord.enabled", LOCKED), ("telegram.token", LOCKED),
    ("cron", UNCLASSIFIED), ("gateway", UNCLASSIFIED), ("display.runtime_footer", UNCLASSIFIED),
    ("model.entra", UNCLASSIFIED), ("something_new", UNCLASSIFIED), ("agent.something_new", UNCLASSIFIED),
])
def test_classify(path, cls):
    assert classify(path) == cls


def test_the_most_specific_rule_wins_and_locked_breaks_a_tie():
    rules = allowed.rules_for()
    assert rules.best(("hooks", "output_spill", "max_chars")).cls == ALLOWED       # deeper than hooks
    assert rules.best(("hooks", "output_spill", "directory")).cls == LOCKED        # falls back to hooks
    assert rules.best(("providers", "a", "key_cmd")).cls == LOCKED                 # * counts as one key
    rule = allowed.Rule(("x", "*"), ALLOWED, "a")
    lock = allowed.Rule(("x", "y"), LOCKED, "b")
    same = allowed.Rule(("x", "y"), ALLOWED, "c")
    assert max([rule, lock, same], key=allowed._rank) is lock


def test_a_rule_covers_what_is_below_it_except_an_exact_one():
    # compression is allowed as a block (approvals was the example here until 4.2.6 read it key by key)
    found = findings(base(compression={"enabled": True, "nested": {"deep": 1}}, model={"default": "m"}), context=CTX)
    assert found == []
    found = findings(base(model={"default": "m", "entra": {"tenant": "t"}}), context=CTX)
    assert paths(found) == [("model.entra.tenant", UNCLASSIFIED)]                 # model's exact rule stops at model


@pytest.mark.parametrize("extra, path, needle", [
    ({"memory": {"provider": "honcho"}}, "memory.provider", "external memory provider"),
    ({"context": {"engine": "lcm"}}, "context.engine", "context engine"),
    ({"gateway": {"media_delivery_allow_dirs": ["/srv"]}}, "gateway.media_delivery_allow_dirs", "attach files"),
    ({"gateway": {"proxy_url": "http://x"}}, "gateway.proxy_url", "another Hermes server"),
    ({"discord": {"enabled": True}}, "discord.enabled", "Discord is enabled"),
    ({"discord": {"enabled": "false"}}, "discord.enabled", "Discord is enabled"),            # a string is not false
    ({"gateway": {"discord": {"token": "t"}}}, "gateway.discord.token", "bot of its own"),
    ({"platforms": {"discord": {"enabled": True}}}, "platforms.discord.enabled", "bot of its own"),
    ({"telegram": {"enabled": True}}, "telegram.enabled", "telegram is enabled"),
    ({"hooks": {"pre_llm_call": [{"command": "x"}]}}, "hooks.pre_llm_call", "run commands"),
    ({"hooks": {"outbound": [{"url": "http://x"}]}}, "hooks.outbound", "run commands"),
    ({"hooks_auto_accept": True}, "hooks_auto_accept", "every hook"),
    ({"model": {"openai_runtime": "codex_app_server"}}, "model.openai_runtime", "codex app-server"),
    ({"model": {"api_mode": "Codex_App_Server"}}, "model.api_mode", "codex app-server"),
    ({"model": {"codex_bin": "/bin/sh"}}, "model.codex_bin", "binary"),
    ({"providers": {"corp": {"key_cmd": "print-token"}}}, "providers.corp.key_cmd", "command on the host"),
    ({"providers": {"corp": {"transport": "codex_app_server"}}}, "providers.corp.transport", "codex app-server"),
    ({"custom_providers": [{"name": "c", "key_cmd": "x"}]}, "custom_providers", "key_cmd"),
    ({"fallback_providers": [{"provider": "c", "api_mode": "codex_app_server"}]}, "fallback_providers", "api_mode"),
    ({"fallback_model": {"provider": "c", "key_cmd": "x"}}, "fallback_model.key_cmd", "key_cmd"),
    ({"secrets": {"bitwarden": {"enabled": True}}}, "secrets.bitwarden.enabled", "secret manager"),
    ({"plugins": {"enabled": ["ctx_discord_policy", "other_plugin"]}}, "plugins.enabled", "other_plugin"),
    ({"plugins": {"enabled": "ctx_discord_policy"}}, "plugins.enabled", "not a list"),
    ({"plugins": {"isolation": "host"}}, "plugins.isolation", "launcher"),
    ({"plugins": {"host": {"launcher": ["firejail"]}}}, "plugins.host.launcher", "argv prefix"),
    ({"plugins": {"entries": {"x": {"allow_tool_override": True}}}}, "plugins.entries.x.allow_tool_override", "widens"),
    ({"plugins": {"mcp_tools": {"worker": {"enabled": True}}}}, "plugins.mcp_tools.worker.enabled", "MCP servers"),
    ({"plugins": {"mcp_tools": {"worker": {"include": ["a"]}}}}, "plugins.mcp_tools.worker.include", "MCP servers"),
    ({"skills": {"inline_shell": True}}, "skills.inline_shell", "shell lines"),
    ({"skills": {"external_dirs": ["/srv/skills"]}}, "skills.external_dirs", "skill sources"),
    ({"skills": {"config": {"k": "~/x"}}}, "skills.config.k", "skill sources"),
    ({"stt": {"provider": "local_command"}}, "stt.provider", "not one of Hermes' own providers"),
    ({"tts": {"provider": "mine"}}, "tts.provider", "not one of Hermes' own providers"),
    ({"tts": {"providers": {"mine": {"type": "command", "command": "say"}}}}, "tts.providers.mine.type", "command"),
    ({"agent": {"coding_context": "on"}}, "agent.coding_context", "coding posture"),
    ({"agent": {"coding_context": True}}, "agent.coding_context", "coding posture"),
    ({"security": {"redact_phone_numbers": False}}, "security.redact_phone_numbers", "phone numbers"),
    ({"security": {"allow_private_urls": True}}, "security.allow_private_urls", "private addresses"),
    ({"security": {"fake_ip_ranges": ["198.18.0.0/15"]}}, "security.fake_ip_ranges", "private addresses"),
    ({"terminal": {"backend": "docker"}}, "terminal.backend", "must be local"),
])
def test_locked_paths_and_refused_values(extra, path, needle):
    found = findings(base(**extra), context=CTX)
    hit = [f for f in found if f.path == path]
    assert hit and hit[0].kind == LOCKED and not hit[0].unlockable, found
    assert needle in hit[0].text, hit[0].text
    assert findings(base(**extra), context=CTX, unlocked=[path, path.split(".")[0]]) == found   # no unlocking


@pytest.mark.parametrize("extra", [
    {"memory": {"provider": ""}}, {"context": {"engine": "compressor"}}, {"hooks": {}}, {"hooks_auto_accept": False},
    {"gateway": {"proxy_url": ""}}, {"discord": {"enabled": False, "require_mention": True}},
    {"model": {"openai_runtime": "auto", "api_mode": "chat_completions", "default": "m", "provider": "p"}},
    {"agent": {"coding_context": "auto"}}, {"agent": {"coding_context": "off"}}, {"agent": {"coding_context": "focus"}},
    {"security": {"redact_phone_numbers": True, "allow_private_urls": False, "allow_lazy_installs": True}},
    {"plugins": {"isolation": "in_process", "host": {"launcher": []}, "enabled": ["ctx_discord_policy"]}},
    {"plugins": {"mcp_tools": {"worker": {"enabled": False, "include": []}, "other": {}}}},    # a server turned off
    {"skills": {"inline_shell": False, "external_dirs": [], "platform_disabled": {"discord": ["a"]}}},
    {"stt": {"provider": "groq", "groq": {"model": "m"}}}, {"tts": {"provider": "edge", "edge": {"voice": "v"}}},
    {"terminal": {"backend": "local", "timeout": 30}},
    {"custom_providers": [{"name": "c", "base_url": "http://x", "api_key": "k"}]},
    {"_config_version": 22, "onboarding": {"seen": {"x": True}}, "telemetry": {"shared_metrics": {"enabled": False}},
     "known_plugin_toolsets": {"discord": []}, "_default_plugins_installed": []},
    {"cron": None, "mcp_servers": {}, "quick_commands": {}, "honcho": {}},    # known, empty, no default lost (4.2.7:
                                                                              # an unknown key also counts when empty)
    {"secrets": {"onepassword": {"enabled": False}}, "model": {"codex_bin": ""},
     "hooks": {"pre_llm_call": []}, "telegram": {"enabled": False, "token": ""}},       # locked, but off
])
def test_values_that_do_no_harm(extra):
    assert findings(base(**extra), context=CTX) == []


def test_platform_names_from_hermes_extend_the_platform_rules():
    """Changed in 4.2.4: a name the check does not know has its ``enabled`` (and ``token``) locked already (it may be
    a platform a plugin registers); a name the running Hermes gives has its whole block locked."""
    config = base(newchat={"enabled": True, "server": "s"})
    assert paths(findings(config, context=CTX)) == [("newchat.enabled", LOCKED), ("newchat.server", UNCLASSIFIED)]
    found = findings(config, context=Context(workspace=WS, platforms=frozenset({"newchat"})))
    assert paths(found) == [("newchat.enabled", LOCKED), ("newchat.server", LOCKED)]
    assert classify("newchat.enabled", platforms=["newchat"]) == LOCKED
    assert classify("newchat.server") == UNCLASSIFIED and classify("newchat.server", platforms=["NewChat"]) == LOCKED


def test_bundled_platform_plugins_may_be_enabled():
    config = base(plugins={"enabled": ["ctx_discord_policy", "platforms/irc", "irc"]})
    assert findings(config, context=Context(workspace=WS, platform_plugins=frozenset({"platforms/irc", "irc"}))) == []
    assert paths(findings(config, context=CTX)) == [("plugins.enabled", LOCKED)]


@pytest.mark.parametrize("change, path, needle", [
    ({"terminal": {"cwd": "."}}, "terminal.cwd", "not '" + WS + "'"),
    ({"terminal": {"cwd": "/root"}}, "terminal.cwd", "empty folder"),
    ({"memory": {"memory_enabled": True}}, "memory.memory_enabled", "MEMORY.md"),
    ({"memory": {"user_profile_enabled": "false"}}, "memory.user_profile_enabled", "USER.md"),   # a string
    ({"gateway": {"strict": False}}, "gateway.strict", "trusted folders"),
    ({"display": {"credits_notices": True}}, "display.credits_notices", "members' chats"),
    ({"plugins": {"auto_apply": True}}, "plugins.auto_apply", "no operator moved there"),
    ({"plugins": {"auto_apply": "false"}}, "plugins.auto_apply", "no operator moved there"),     # a string
    ({"platform_toolsets": {"discord": ["ctx_discord_policy", "no_mcp", "terminal"]}}, "platform_toolsets.discord",
     "no MCP"),
    ({"platform_toolsets": {"discord": ["ctx_discord_policy"]}}, "platform_toolsets.discord", "no MCP"),
    ({"platform_toolsets": {"discord": "ctx_discord_policy,no_mcp"}}, "platform_toolsets.discord", "no MCP"),
    ({"platform_toolsets": {"discord": ["ctx_discord_policy", "no_mcp", "no_mcp"]}}, "platform_toolsets.discord",
     "no MCP"),
])
def test_a_required_value_that_differs(change, path, needle):
    config = base()
    for key, value in change.items():
        config[key] = {**config.get(key, {}), **value}
    found = findings(config, context=CTX)
    assert paths(found) == [(path, REQUIRED)] and needle in found[0].text, found
    assert findings(config, context=CTX, unlocked=[path, path.split(".")[0]]) == found


def test_the_order_of_the_toolsets_does_not_matter():
    config = base(platform_toolsets={"discord": ["no_mcp", "ctx_discord_policy"]})
    assert findings(config, context=CTX) == []


def test_a_missing_required_value_and_an_unreadable_section():
    config = base()
    del config["terminal"]
    config["memory"] = "off"
    found = findings(config, context=CTX)
    assert paths(found) == [("memory", LOCKED), ("memory.memory_enabled", REQUIRED),
                            ("memory.user_profile_enabled", REQUIRED), ("terminal.cwd", REQUIRED)]
    assert "is not set (the plugin sets it to '" + WS + "')" in found[3].text


def test_without_a_known_workspace_terminal_cwd_never_passes():
    assert paths(findings(base(), context=Context())) == [("terminal.cwd", REQUIRED)]


# ── agent.disabled_toolsets: every toolset Hermes could add, at least ───────────────────────────────

OFF = frozenset({"x_search", "terminal", "operator_tools"})
OFF_CTX = Context(workspace=WS, toolsets_off=OFF)


def _off(value) -> dict:
    return base(agent={"disabled_toolsets": value})


def test_the_toolsets_hermes_could_add_must_all_be_turned_off():
    assert paths(findings(base(), context=OFF_CTX)) == [("agent.disabled_toolsets", REQUIRED)]
    assert "is not set; it needs operator_tools, terminal, x_search" in findings(base(), context=OFF_CTX)[0].text
    found = findings(_off(["x_search"]), context=OFF_CTX)
    assert paths(found) == [("agent.disabled_toolsets", REQUIRED)]
    assert "lacks operator_tools, terminal:" in found[0].text and found[0].text.endswith("apply adds them")
    assert findings(_off(["terminal", "x_search", "operator_tools"]), context=OFF_CTX) == []


def test_the_operator_may_turn_off_more_toolsets():
    assert findings(_off(["memory", "terminal", "x_search", "operator_tools", "ctx_discord_policy"]),
                    context=OFF_CTX) == []


def test_a_text_is_no_list_of_toolsets():
    """A text is no YAML list, whatever Hermes makes of it (``parse_config_string_list``: one name, or a list literal
    as ``hermes config set`` writes lists): the plugin adds its entries to a YAML list only."""
    for value in ("x_search,terminal,operator_tools", "['x_search', 'terminal', 'operator_tools']", ""):
        found = findings(_off(value), context=OFF_CTX)
        assert paths(found) == [("agent.disabled_toolsets", REQUIRED)] and "not a YAML list" in found[0].text, value


def test_toolsets_hermes_cannot_name_fail_and_none_known_asks_for_nothing():
    found = findings(base(), context=Context(workspace=WS, toolsets_off=None))
    assert paths(found) == [("agent.disabled_toolsets", REQUIRED)] and "cannot be known" in found[0].text
    assert findings(base(), context=CTX) == []                     # without Hermes: nothing to turn off
    assert findings(_off([]), context=CTX) == [] and findings(_off(None), context=CTX) == []


def test_the_toolsets_to_turn_off_are_set_by_the_plugin_and_no_entry_opens_them():
    assert classify("agent.disabled_toolsets") == REQUIRED
    assert "set by the plugin" in allowed.unlock_problem("agent.disabled_toolsets")
    found = findings(base(), context=OFF_CTX, unlocked=["agent", "agent.disabled_toolsets"])
    assert paths(found) == [("agent.disabled_toolsets", REQUIRED)]
    assert "agent.disabled_toolsets" not in allowed.required_values(WS)      # written entry by entry, not as a value


def test_a_configuration_that_is_no_mapping():
    found = findings(["a"], context=CTX)
    assert len(found) == 1 and "not a mapping" in found[0].text


def test_unclassified_paths_are_findings_until_the_operator_allows_them():
    config = base(cron={"jobs_dir": "x"}, gateway={"trust_env": True}, brand_new={"a": {"b": 1}})
    found = findings(config, context=CTX)
    assert paths(found) == [("brand_new.a.b", UNCLASSIFIED), ("cron.jobs_dir", UNCLASSIFIED),
                            ("gateway.trust_env", UNCLASSIFIED)]
    assert all(f.unlockable for f in found)
    assert "is not on the list of settings a member profile may carry" in found[0].text
    assert findings(config, context=CTX, unlocked=["cron", "gateway.trust_env", "brand_new.a"]) == []
    assert paths(findings(config, context=CTX, unlocked=["cron.jobs"])) == paths(found)   # whole keys only
    assert paths(findings(config, context=CTX, unlocked=["brand_new.a.b.c"])) == paths(found)


def test_a_prefix_allows_only_what_is_not_classified_below_it():
    config = base(gateway={"trust_env": True, "proxy_url": "http://x", "strict": False})
    found = findings(config, context=CTX, unlocked=["gateway"])
    assert paths(found) == [("gateway.proxy_url", LOCKED), ("gateway.strict", REQUIRED)]


@pytest.mark.parametrize("entry, needle", [
    ("hooks", "locked"), ("hooks.outbound", "locked"), ("gateway.proxy_url", "locked"), ("secrets", "locked"),
    ("terminal.cwd", "set by the plugin"), ("memory.memory_enabled", "set by the plugin"),
    ("", "not a dotted key path"), ("a..b", "not a dotted key path"), ("cron.*", "not a dotted key path"),
    ("a. b", "not a dotted key path"), ("gateway.api_server", "locked"),
])
def test_entries_that_allow_nothing(entry, needle):
    problem = allowed.unlock_problem(entry)
    assert problem and needle in problem


@pytest.mark.parametrize("entry", ["cron", " cron ", "gateway", "gateway.trust_env", "display.runtime_footer",
                                   "model.entra",
                                   "anything_new.below"])
def test_entries_that_allow(entry):
    assert allowed.unlock_problem(entry) is None


def test_a_locked_entry_unlocks_nothing_even_below_it():
    config = base(hooks={"pre_llm_call": [{"command": "x"}]})
    assert findings(config, context=CTX, unlocked=["hooks", "hooks.pre_llm_call"]) == findings(config, context=CTX)


def test_secret_values_are_never_shown():
    found = findings(base(custom_providers=[{"name": "c", "api_key": "SECRET-123", "key_cmd": "x"}],
                          providers={"p": {"api_key": "SECRET-456", "key_cmd": "print"}}), context=CTX)
    assert found and not any("SECRET" in f.text for f in found)
    long_value = "x" * 500
    found = findings(base(terminal={"cwd": long_value}), context=CTX)
    assert len(found[0].text) < 400


def test_lists_are_read_whole_by_their_rule():
    found = findings(base(hooks={"pre_llm_call": []}, skills={"external_dirs": []},
                          plugins={"enabled": []}), context=CTX)
    assert found == []
    found = findings(base(command_allowlist=["rm -rf"], toolsets=["all"]), context=CTX)
    assert found == []


def test_keys_that_are_not_text_are_read_as_text():
    config = base(discord={"channel_overrides": {123456789012345678: {"system_prompt": "be brief"}}})
    assert findings(config, context=CTX) == []
    config = base(**{"1": {"x": 1}})
    assert paths(findings(config, context=CTX)) == [("1.x", UNCLASSIFIED)]


def test_known_unclassified_paths_are_documented_and_not_classified():
    for path in allowed.UNCLASSIFIED_KNOWN:
        assert classify(path) == UNCLASSIFIED, path
        assert allowed.is_known_unclassified(path)
        assert allowed.UNCLASSIFIED_KNOWN[path].strip()
    assert allowed.is_known_unclassified("cron.anything")
    assert not allowed.is_known_unclassified("brand_new")


def test_every_rule_has_a_reason_and_a_valid_class():
    for rule in allowed.RULES + allowed._platform_rules(allowed.PLATFORMS):
        assert rule.cls in (ALLOWED, LOCKED) and rule.why.strip() and rule.pattern and all(rule.pattern), rule
    for path, spec in allowed.REQUIRED_VALUES.items():
        assert spec.why.strip() and spec.where.strip(), path


def test_no_path_is_both_required_and_ruled_otherwise():
    rules = allowed.rules_for()
    for path in allowed.REQUIRED_VALUES:
        rule = rules.best(path)
        assert rule is None or rule.cls == ALLOWED, path            # platform_toolsets.* is allowed, discord required


def test_the_module_does_no_io():
    import inspect

    source = inspect.getsource(allowed)
    for name in ("open(", "import os", "pathlib", "hermes_api", "subprocess"):
        assert name not in source, name


# ── ${VAR} references ────────────────────────────────────────────────────────────────────────────────

@pytest.mark.parametrize("extra, path", [
    ({"agent": {"system_prompt": "You help. Key: ${OPENROUTER_API_KEY}"}}, "agent.system_prompt"),
    ({"model": {"openai_runtime": "${RUNTIME}"}}, "model.openai_runtime"),
    ({"model": {"default": "${MODEL}"}}, "model.default"),
    ({"personalities": {"kind": {"system_prompt": "${X}"}}}, "personalities.kind.system_prompt"),
    ({"model": {"api_key": "prefix-${KEY}"}}, "model.api_key"),                # a key built around a reference
    ({"custom_providers": [{"name": "c", "base_url": "${URL}", "context_length": "${N}"}]},
     "custom_providers.0.context_length"),
    ({"discord": {"channel_overrides": {"1": {"system_prompt": "${env:SECRET}"}}}},
     "discord.channel_overrides.1.system_prompt"),
])
def test_a_reference_outside_a_providers_key_or_address_is_refused(extra, path):
    found = {f.path: f for f in findings(base(**extra), context=CTX)}
    assert path in found and found[path].kind == LOCKED and "${...} reference" in found[path].text, found
    assert "OPENROUTER_API_KEY" not in found[path].text and "SECRET" not in found[path].text
    assert "its extra_headers may hold one, as one text or in a header of a mapping of names to values" in found[path].text


@pytest.mark.parametrize("extra", [
    {"model": {"provider": "openrouter", "api_key": "${OPENROUTER_API_KEY}", "base_url": "${OPENROUTER_BASE_URL}"}},
    {"providers": {"corp": {"api_key": " ${env:CORP_KEY} ", "base_url": "${CORP_URL}"}}},
    {"custom_providers": [{"name": "c", "base_url": "${URL}", "api_key": "${KEY}"}]},
    {"model": {"extra_headers": {"Authorization": "Bearer ${TOKEN}"}}},
    {"model": {"extra_headers": {"api_key": "${KEY}", "base_url": "${URL}", "extra_headers": "${X}"}}},     # headers' names
    {"providers": {"corp": {"extra_headers": {"api_key": "${KEY}", "base_url": "${URL}", "extra_headers": "${X}"}}}},
    {"custom_providers": [{"name": "c", "extra_headers": {"api_key": "${KEY}", "base_url": "${URL}", "extra_headers": "${X}"}}]},
    {"agent": {"system_prompt": "costs $5 {per} hour"}},                         # no reference
])
def test_references_where_operators_write_them_pass(extra):
    assert paths(findings(base(**extra), context=CTX)) == []


NAMED = {"key": {"api_key": "${X}"}, "address": {"base_url": "${X}"}, "header": {"extra_headers": {"Authorization": "${X}"}},
         "deeper": {"a": {"api_key": "${X}"}}, "deeper_header": {"a": {"extra_headers": {"b": "Text ${X}"}}},
         "in_a_list": [{"api_key": "${X}"}], "text_in_a_header": {"extra_headers": {"a": "Text ${X}"}},
         "header_named_key": {"extra_headers": {"api_key": "${X}"}}, "header_named_address": {"extra_headers": {"base_url": "${X}"}},
         "header_named_headers": {"extra_headers": {"extra_headers": "${X}"}}}


@pytest.mark.parametrize("held", NAMED)
def test_a_reference_is_refused_by_its_place_whatever_the_key_it_stands_at_is_called(held):
    """A reference passes as a provider's key, address or header in that provider's entry. In a mapping at any other key it is
    part of that key's value, also where a key in it is called ``api_key``, and no entry of ``member_profile_keys`` opens it
    (the review bot on PR #957). The one key asked here at which ``{"api_key": ...}`` is a header is ``model.extra_headers``."""
    context = Context(workspace=WS, defaults=_reviewed_defaults())
    keys = {".".join(p) for p, v in _leaves(_reviewed_defaults())} | set(allowed.UNCLASSIFIED_KNOWN)
    keys |= {".".join(r.pattern) for r in allowed.RULES if "*" not in r.pattern and not r.block}
    keys |= {"personalities.kind", "platform_hints.discord", "brand_new.key"}
    keys -= {".".join(p) for p in allowed.PROVIDER_ENTRIES} | {"providers", "custom_providers", "fallback_providers", "auxiliary"}
    passed = []
    for path in sorted(keys):
        parts = allowed.split(path)
        if parts in allowed.REQUIRED_VALUES:
            continue
        unlocked = [path] if classify(path) == UNCLASSIFIED else []
        found = [f for f in findings(_at(path, NAMED[held]), context=context, unlocked=unlocked) if f.keys[:len(parts)] == parts]
        if not found:
            passed.append(path)
        assert all(not f.unlockable for f in found), (path, found)
    assert len(keys) > 900 and {"agent.system_prompt", "tts.gemini.style", "model.extra_headers"} <= keys
    assert passed == (["model.extra_headers"] if held in ("key", "address") else [])


ENTRIES = ["model", "model.aliases.*", "model_aliases.*", "providers.*", "custom_providers", "custom_providers.[]",
           "fallback_providers", "fallback_providers.[]", "fallback_model", "fallback_model.[]", "delegation", "auxiliary.*",
           "auxiliary.*.fallback_chain.[]", "image_gen.*", "video_gen.*", "voice.gpt_live", "voice.grok_live",
           "voice.gemini_live", "voice.elevenlabs_live", *(f"stt.{name}" for name in sorted(allowed.STT_PROVIDERS)),
           *(f"tts.{name}" for name in sorted(allowed.TTS_PROVIDERS))]


def _references_in(entry: str, held) -> list[list[tuple]]:
    """Where the check names a reference in a provider's ``entry`` that holds ``held`` (the keys from the entry on): with the
    running Hermes' defaults, with none it knows, and without. ``[]`` in ``entry``: an item of a list, the first one."""
    value, above = held, allowed.split(entry.replace("*", "corp"))
    for key in reversed(above):
        value = [value] if key == "[]" else {key: value}
    unlocked = [entry.replace("*", "corp").partition(".[]")[0]]
    return [[f.keys[len(above):] for f in findings(value, context=Context(workspace=WS, defaults=defaults), unlocked=unlocked)
             if "reference" in f.text] for defaults in (_reviewed_defaults(), {}, None)]


@pytest.mark.parametrize("entry", ENTRIES)
def test_a_reference_passes_in_every_entry_of_a_provider(entry):
    """The other side, at each place of the list, with the running Hermes' defaults and without."""
    assert {".".join(path) for path in allowed.PROVIDER_ENTRIES} == set(ENTRIES)
    held = {"api_key": "${KEY}", "base_url": " ${env:URL} ", "extra_headers": {"Authorization": "Bearer ${TOKEN}"}}
    assert _references_in(entry, held) == [[], [], []]


@pytest.mark.parametrize("name", ["api_key", "base_url", "extra_headers"])
@pytest.mark.parametrize("entry", ENTRIES)
def test_a_header_may_hold_a_reference_whatever_the_header_is_called(entry, name):
    """Also as a part of its value, as every header (the review bot on PR #957)."""
    for value in ("${X}", "Bearer ${X}"):
        assert _references_in(entry, {"extra_headers": {name: value}}) == [[], [], []], value


@pytest.mark.parametrize("entry", ENTRIES)
def test_the_headers_of_an_entry_may_be_one_reference_as_a_whole(entry):
    assert _references_in(entry, {"extra_headers": "${X}"}) == [[], [], []]


@pytest.mark.parametrize("headers, at", [
    (["${X}"], ("0",)),
    (["a", "Bearer ${X}"], ("1",)),                # at any item, and as a part of it
    ([["${X}"]], ("0", "0")),
    ({"a": ["${X}"]}, ("a", "0")),
    ([{"a": "${X}"}], ("0", "a")),
    ([{"api_key": "${X}"}], ("0", "api_key")),
    ([{"extra_headers": "${X}"}], ("0", "extra_headers")),
])
@pytest.mark.parametrize("entry", ENTRIES)
def test_an_item_of_a_list_is_no_header(entry, headers, at):
    """A header has a name: it is an entry of the mapping ``extra_headers``. An item of a list has none, at any depth (the
    second review of PR #957). Red on 4.2.23 for the first two: an item counted as a header called ``0``."""
    assert _references_in(entry, {"extra_headers": headers}) == [[("extra_headers", *at)]] * 3


@pytest.mark.parametrize("name", ["0", 0, "1"])
@pytest.mark.parametrize("entry", ENTRIES)
def test_a_header_may_be_called_by_a_number(entry, name):
    """The other side: in a mapping it is a header's name, also where YAML reads it as a number."""
    assert _references_in(entry, {"extra_headers": {name: "${X}", "a": "Bearer ${X}"}}) == [[], [], []]


BESIDE_THE_ENTRIES = {
    "auxiliary": ["free_only", "openrouter_model", "stream_only_base_urls", "transient_retries"],
    "image_gen": ["backend", "cloud_provider", "max_parallel_requests", "model", "provider", "use_gateway"],
    "video_gen": ["backend", "cloud_provider", "model", "provider", "use_gateway"],
    "providers": [], "model.aliases": [], "model_aliases": []}

REFERENCES = [                                      # what an entry of a provider may hold, and where the reference stands in it
    ({"api_key": "${X}"}, ("api_key",)), ({"base_url": "${X}"}, ("base_url",)),
    ({"extra_headers": {"a": "Bearer ${X}"}}, ("extra_headers", "a")), ({"extra_headers": "${X}"}, ("extra_headers",)),
]
A_CHAIN = ({"fallback_chain": [{"api_key": "${X}"}]}, ("fallback_chain", "0", "api_key"))


def test_the_table_names_every_setting_beside_the_entries():
    """A row for each section that maps names to entries, and in it every key that holds one value or a list by the defaults
    of the Hermes versions the allowlist was checked against. (``image_gen`` and ``video_gen`` have no defaults: the contract
    test asks the running Hermes.)"""
    assert {".".join(section): sorted(keys) for section, keys in allowed.BESIDE_THE_ENTRIES.items()} == BESIDE_THE_ENTRIES
    assert set(BESIDE_THE_ENTRIES) == {entry.partition(".*")[0] for entry in ENTRIES if "*" in entry}
    for section, named in BESIDE_THE_ENTRIES.items():
        held = _reviewed_defaults()
        for key in section.split("."):
            held = held.get(key) if isinstance(held, dict) else None
        single = {key for key, value in (held or {}).items() if not isinstance(value, dict)}
        assert single == (set(named) if section == "auxiliary" else set()), section


@pytest.mark.parametrize("held, at", [*REFERENCES, A_CHAIN])
@pytest.mark.parametrize("path", [f"{section}.{key}" for section, keys in BESIDE_THE_ENTRIES.items() for key in keys])
def test_a_setting_beside_the_entries_is_no_entry_of_a_provider(path, held, at):
    """``auxiliary.<task>`` and ``image_gen.<provider>`` are entries; a key beside them that holds one value or a list is none,
    with the running Hermes' defaults and also where it cannot say them, whatever the operator allows (the second review of
    PR #957, and the review of #961)."""
    assert _references_in(path, held) == [[at]] * 3


def test_a_setting_beside_the_entries_only_the_running_hermes_knows_is_no_entry_either():
    for section in BESIDE_THE_ENTRIES:
        for value, passes in ((1, False), ([], False), ("", False), ({}, True), ({"provider": "auto"}, True)):
            context = Context(workspace=WS, defaults=_at(f"{section}.brand_new", value))
            for held, _ in (*REFERENCES, A_CHAIN) if section == "auxiliary" else REFERENCES:
                found = [f for f in findings(_at(f"{section}.brand_new", held), context=context, unlocked=[section])
                         if "reference" in f.text]
                assert (found == []) is passes, (section, value, held, found)


@pytest.mark.parametrize("path, held", [
    ("model", {"api_key": "${X}"}), ("fallback_providers", [{"api_key": "${X}"}]), ("model.aliases", {"corp": {"api_key": "${X}"}}),
    ("auxiliary.vision.fallback_chain", [{"api_key": "${X}"}]),
])
def test_a_default_of_what_the_entries_stand_in_closes_none_of_them(path, held):
    """A list of entries is empty by default, and a section may be a text (``model``): neither says what an entry in it is."""
    for value in ([], "", None):
        context = Context(workspace=WS, defaults=_at(path, value))
        assert [f for f in findings(_at(path, held), context=context) if "reference" in f.text] == [], value


@pytest.mark.parametrize("held, at", [*REFERENCES, A_CHAIN])
@pytest.mark.parametrize("section", [*BESIDE_THE_ENTRIES, "model", "delegation", "voice", "voice.gpt_live", "stt", "stt.openai", "tts",
                                     "tts.openai"])
def test_an_item_of_a_list_is_no_named_entry(section, held, at):
    """An entry in these sections has a name, a key of the mapping the section is. An item of a list there has none, so
    ``auxiliary: [{"api_key": ...}]`` holds no task called ``0`` (the review of PR #961)."""
    assert _references_in(f"{section}.[]", held) == [[at]] * 3
    assert _references_in(f"{section}.[].[]", held) == [[at]] * 3


@pytest.mark.parametrize("held, at", REFERENCES)
@pytest.mark.parametrize("name", ["corp", "provider", "model", "name", "base_url", "0"])
@pytest.mark.parametrize("section", ["custom_providers", "fallback_providers", "fallback_model", "auxiliary.vision.fallback_chain"])
def test_a_named_block_is_no_item_of_a_list_of_entries(section, name, held, at):
    """The other way round: in a section that is a list of entries, a key of a mapping is a setting of the one entry the
    mapping is, or nothing, and none of the entries, whatever it is called."""
    assert _references_in(f"{section}.{name}", held) == [[at]] * 3
    assert _references_in(f"{section}.[].{name}", held) == [[at]] * 3


def test_entries_beside_the_settings_of_their_section_pass():
    """Every item of the lists, and names that are numbers, or those of a setting in another section."""
    entry = {"api_key": "${X}", "base_url": "${X}", "extra_headers": {"a": "Bearer ${X}"}}
    config = base(
        image_gen={"provider": "openai", "model": "m", "max_parallel_requests": 2, "openai": entry, "free_only": entry},
        video_gen={"provider": "fal", "use_gateway": False, "fal": entry, "max_parallel_requests": entry},
        auxiliary={"free_only": True, "stream_only_base_urls": ["https://x.invalid"], "model": entry, 0: entry,
                   "vision": {**entry, "fallback_chain": [entry, entry]}},
        providers={"model": entry, "provider": entry, "0": entry}, model_aliases={"free_only": entry, 0: entry},
        custom_providers=[{"name": "a", **entry}, {"name": "b", **entry}], fallback_providers=[entry, entry])
    for defaults in (_reviewed_defaults(), {}, None):
        found = findings(config, context=Context(workspace=WS, defaults=defaults), unlocked=["image_gen", "video_gen", "model_aliases"])
        assert [f for f in found if "reference" in f.text] == []


@pytest.mark.parametrize("held, at", [
    ({"extra_headers": {"extra_headers": {"a": "${X}"}}}, ("extra_headers", "extra_headers", "a")),   # headers in a header
    ({"extra_headers": {"extra_headers": {"api_key": "${X}"}}}, ("extra_headers", "extra_headers", "api_key")),
    ({"extra_headers": {"extra_headers": {"extra_headers": "${X}"}}}, ("extra_headers", "extra_headers", "extra_headers")),
    ({"extra_headers": {"api_key": {"a": "${X}"}}}, ("extra_headers", "api_key", "a")),              # a header is one text
    ({"extra_headers": {"api_key": {"api_key": "${X}"}}}, ("extra_headers", "api_key", "api_key")),
    ({"api_key": {"api_key": "${X}"}}, ("api_key", "api_key")),                                      # a key is one, too
    ({"api_key": {"extra_headers": {"a": "${X}"}}}, ("api_key", "extra_headers", "a")),
    ({"api_key": "Text ${X}"}, ("api_key",)),                                                         # as a whole, or not at all
    ({"base_url": "https://${X}/v1"}, ("base_url",)),
])
@pytest.mark.parametrize("entry", ENTRIES)
def test_a_reference_deeper_in_a_providers_entry_is_refused(entry, held, at):
    """The entry opens its own key, address and headers, and nothing in a mapping that stands at one of them, also where the
    section can be an entry or a list of them (``custom_providers``)."""
    assert _references_in(entry, held) == [[at], [at], [at]]


def test_the_reason_without_a_value():
    assert allowed.why("context.engine", LOCKED).startswith("context.engine is set to a value the check refuses")
    assert "is not on the list" in allowed.why("brand_new.key", UNCLASSIFIED)
    assert allowed.why("terminal.cwd", REQUIRED).startswith("terminal.cwd does not hold the value the plugin writes")


def test_the_website_blocklist_is_allowed_but_its_host_files_are_not_classified():
    assert classify("security.website_blocklist") == ALLOWED
    assert classify("security.website_blocklist.domains") == ALLOWED
    assert classify("security.website_blocklist.shared_files") == UNCLASSIFIED
    assert allowed.is_known_unclassified("security.website_blocklist.shared_files")
    cfg = base(security={"website_blocklist": {"enabled": True, "domains": ["x.invalid"], "shared_files": []}})
    assert paths(findings(cfg, context=CTX)) == []
    cfg = base(security={"website_blocklist": {"shared_files": ["/etc/blocklist.txt"]}})
    assert paths(findings(cfg, context=CTX)) == [("security.website_blocklist.shared_files", UNCLASSIFIED)]
    assert paths(findings(cfg, context=CTX, unlocked=["security.website_blocklist.shared_files"])) == []


# ── the keys Hermes 1.0.1 to 1.0.4 and main added to DEFAULT_CONFIG (issue #602), one decision each ────

@pytest.mark.parametrize("path", [
    "agent.audio_input_mode", "agent.video_input_mode",          # the member's own attachments, media or note
    "display.answer_wrap", "display.prompt_suggestions",           # CLI wrapping; composer ghost text, not Discord
    "security.require_https_downloads",                            # only narrows Hermes' package downloads
    "worktree_min_free_gb",                                        # a disk margin; no member's turn creates a worktree
    "stt.gemini", "stt.gemini.model", "stt.gemini.language", "stt.gemini.mode",
])
def test_keys_hermes_1_0_added_that_open_nothing_are_allowed(path):
    assert classify(path) == ALLOWED


def test_the_gemini_speech_to_text_address_is_left_to_the_operator():
    """Where the member's audio and the profile's Google key would go instead of Google: not classified, a finding
    unless the operator allows it."""
    assert classify("stt.gemini.base_url") == UNCLASSIFIED
    found = findings(base(stt={"gemini": {"model": "gemini-transcribe-1", "base_url": "http://10.0.0.1"}}), context=CTX)
    assert paths(found) == [("stt.gemini.base_url", UNCLASSIFIED)]
    assert findings(base(stt={"gemini": {"base_url": "http://10.0.0.1"}}), context=CTX,
                    unlocked=["stt.gemini.base_url"]) == []


@pytest.mark.parametrize("value, finding", [(0, False), ("0", False), (None, False), ("", False), (8642, True),
                                            ("8642", True), (False, True), (0.0, True)])
def test_the_gateways_private_port_passes_only_unpinned(value, finding):
    """``gateway.api_port`` (Hermes 1.0.1): only Hermes' default, an ephemeral port, passes; no entry opens it."""
    assert classify("gateway.api_port") == LOCKED
    assert allowed.unlock_problem("gateway.api_port") is not None
    found = paths(findings(base(gateway={"api_port": value}), context=CTX))
    assert (("gateway.api_port", LOCKED) in found) is finding, found


# ── the keys Hermes main added after 1.0.6 (9b57a85c8ff, NousResearch/hermes-agent#172209), one decision each ───

@pytest.mark.parametrize("value", [True, False])
@pytest.mark.parametrize("key", ["ssh_sync_files", "ssh_passthrough_env"])
def test_the_ssh_terminals_transfer_switches_are_allowed_while_the_backend_stays_local(key, value):
    """``terminal.ssh_sync_files`` (uploads the profile's skills, credential files and caches to the SSH host and
    copies changes back) and ``terminal.ssh_passthrough_env`` (forwards the variables a skill or
    ``terminal.env_passthrough`` names to that host): Hermes reads them only when it builds an SSH terminal, which a
    member profile, whose backend must be local, never does. Either value passes, in ``config.yaml`` and as the
    ``TERMINAL_SSH_*`` name of the profile's ``.env`` Hermes projects onto the key; the backend they act on stays
    refused."""
    assert classify(f"terminal.{key}") == ALLOWED
    assert findings(base(terminal={key: value}), context=CTX) == []
    name = f"TERMINAL_{key.upper()}"
    env = allowed.EnvContext(terminal={name: key, "TERMINAL_ENV": "backend"})
    assert allowed.env_findings({name: str(value).lower()}, context=env) == []
    assert paths(findings(base(terminal={key: value, "backend": "ssh"}), context=CTX)) == \
        [("terminal.backend", LOCKED)]
    assert paths(allowed.env_findings({name: str(value).lower(), "TERMINAL_ENV": "ssh"}, context=env)) == \
        [("env:TERMINAL_ENV", LOCKED)]


@pytest.mark.parametrize("unlocked", [[], ["terminal.env_type"], ["terminal"]])
def test_the_legacy_terminal_env_type_is_held_to_local_like_the_backend_whatever_the_operator_allows(unlocked):
    """Hermes reads ``terminal.env_type`` as the backend when ``terminal.backend`` is absent
    (``hermes_cli/terminal_env.py:81-88``): another value than ``local`` is refused, also when the operator's
    ``member_profile_keys`` names the key or the ``terminal`` block; ``local`` and no value pass."""
    for value in ("ssh", "docker", " SSH"):
        assert paths(findings(base(terminal={"env_type": value}), context=CTX, unlocked=unlocked)) == \
            [("terminal.env_type", LOCKED)], value
    for value in ("local", " Local", None):
        assert findings(base(terminal={"env_type": value}), context=CTX, unlocked=unlocked) == [], value
    assert classify("terminal.env_type") == ALLOWED


@pytest.mark.parametrize("backend, env_type, found", [
    ("local", "local", []),
    # Hermes takes backend when it is there; a legacy key that names another backend is refused all the same
    ("local", "ssh", [("terminal.env_type", LOCKED)]),
    ("ssh", "local", [("terminal.backend", LOCKED)]),
    ("ssh", "ssh", [("terminal.backend", LOCKED), ("terminal.env_type", LOCKED)]),
])
def test_with_both_terminal_backend_and_env_type_each_is_held_to_local(backend, env_type, found):
    cfg = base(terminal={"backend": backend, "env_type": env_type})
    assert paths(findings(cfg, context=CTX, unlocked=["terminal.env_type"])) == found


@pytest.mark.parametrize("shipped, name, ok", [
    (None, "gemini", True),                                       # Hermes cannot say: the reviewed list
    (frozenset({"local", "openai", "gemini", "local_command"}), "gemini", True),
    (frozenset({"local", "openai", "local_command"}), "gemini", False),   # a Hermes that does not ship it
    (frozenset({"local", "openai", "local_command", "newcomer"}), "newcomer", False),   # not reviewed
    (frozenset({"local", "openai", "local_command"}), "local_command", False),
])
def test_a_speech_to_text_provider_counts_where_it_is_reviewed_and_the_running_hermes_ships_it(shipped, name, ok):
    context = Context(workspace=WS, stt_providers=shipped)
    found = paths(findings(base(stt={"provider": name}), context=context))
    assert (("stt.provider", LOCKED) not in found) is ok, found


def test_a_plugin_hermes_installed_by_default_may_stay_listed_only_while_plugins_disabled_names_it():
    context = Context(workspace=WS, defaults_off=frozenset({"google"}))
    listed = base(plugins={"enabled": ["ctx_discord_policy", "google"]})
    found = findings(listed, context=context)
    assert [f.path for f in found] == ["plugins.enabled"] and "apply adds it to plugins.disabled" in found[0].text
    assert findings(base(plugins={"enabled": ["ctx_discord_policy", "google"], "disabled": ["google"]}),
                    context=context) == []
    # not one Hermes installed by default: plugins.disabled does not make it pass
    other = findings(base(plugins={"enabled": ["ctx_discord_policy", "someones"], "disabled": ["someones"]}),
                     context=context)
    assert [f.path for f in other] == ["plugins.enabled"] and "another plugin's tools" in other[0].text
    # a text is no list of names for Hermes, and Hermes compares the names exactly
    for disabled in ("google", ["google "], [" google"], ["Google"]):
        assert [f.path for f in findings(base(plugins={"enabled": ["ctx_discord_policy", "google"],
                                                       "disabled": disabled}), context=context)] == \
            ["plugins.enabled"], disabled


# ── Hermes main 6e1207a8890 against 1c995639: every new key and changed default reviewed (4.2.3) ─────────

def test_hermes_does_not_update_the_plugins_of_a_member_profile_by_itself():
    """``plugins.auto_apply``: Hermes 1.0.4 (3250cf5eae1) applies the updates its daily check finds for a profile
    without the key and loads the new code into the running gateway. The plugin writes ``false``; the check asks for
    exactly that (absent, ``true`` or text fail), and no entry of the operator opens it."""
    assert classify("plugins.auto_apply") == REQUIRED
    assert allowed.required_values(WS)["plugins.auto_apply"] is False
    assert not allowed.is_known_unclassified("plugins.auto_apply")
    assert "set by the plugin" in allowed.unlock_problem("plugins.auto_apply")
    assert findings(base(), context=CTX) == []
    config = base()
    del config["plugins"]["auto_apply"]
    found = findings(config, context=CTX)
    assert paths(found) == [("plugins.auto_apply", REQUIRED)], found
    assert "is not set (the plugin sets it to False)" in found[0].text
    assert findings(config, context=CTX, unlocked=["plugins", "plugins.auto_apply"]) == found


# ── Hermes main be67ceb3adc1 against 1.1.2: whether Hermes' session search crosses profiles (4.2.25) ─────────

SEARCH = "session_search.allow_cross_profile"
OTHER = {"inherit_default_logins": False}            # the other setting not every Hermes has, as the plugin writes it (auth)
HAS_IT = [{"session_search": {"allow_cross_profile": True}}, {"session_search": {"allow_cross_profile": False}}]
HAS_IT_NOT = [{}, {"session_search": {}}, {"session_search": None}, {"session_search": {"something_new": True}}, {"agent": {}}]
ENTRIES_FOR_IT = [[], ["session_search"], [SEARCH], ["session_search", SEARCH, "curator"]]


def _searches(section, defaults, unlocked=()):
    config = base(hermes={}, auth=OTHER, **({} if section is None else {"session_search": section}))     # (without the plugin's own)
    return findings(config, context=Context(workspace=WS, defaults=defaults), unlocked=unlocked)


@pytest.mark.parametrize("unlocked", ENTRIES_FOR_IT, ids=len)
@pytest.mark.parametrize("defaults", [*HAS_IT, None], ids=["on", "off", "cannot say"])
def test_a_member_profile_says_that_the_session_search_stays_within_it_where_hermes_has_the_setting(defaults, unlocked):
    """Exactly ``false`` passes, whatever Hermes' own default is and whatever the operator allows: not a missing key, no text
    (``"false"`` neither), number, reference, empty value or mapping. Red on 4.2.24: the key was a finding with every value,
    and a profile without it passed."""
    assert _searches({"allow_cross_profile": False}, defaults, unlocked) == []
    for missing in (None, {}):
        found = _searches(missing, defaults, unlocked)
        assert paths(found) == [(SEARCH, REQUIRED)], found
        assert "is not set (the plugin sets it to False)" in found[0].text
        assert "an apply writes it" in found[0].text and f"config set {SEARCH} false" in found[0].text
        assert not found[0].unlockable
    assert paths(findings({**base(), "session_search": None}, context=Context(workspace=WS, defaults=defaults),
                          unlocked=unlocked)) == [(SEARCH, REQUIRED)]
    assert findings(base(hermes=defaults), context=Context(workspace=WS, defaults=defaults), unlocked=unlocked) == []
    for value in (True, "true", "false", "off", "no", 0, 1, 0.0, None, "", [], {}, [False], {"enabled": False}, "${X}", "${env:X}",
                  "x ${X}"):
        found = _searches({"allow_cross_profile": value}, defaults, unlocked)
        assert [(f.path, f.kind) for f in found][:1] == [(SEARCH, REQUIRED)] and len(found) == 1, (value, found)
        assert "not False" in found[0].text, (value, found)


@pytest.mark.parametrize("unlocked", ENTRIES_FOR_IT, ids=len)
@pytest.mark.parametrize("defaults", HAS_IT_NOT, ids=repr)
def test_where_hermes_does_not_have_the_setting_nothing_is_asked_and_the_value_may_stand_there(defaults, unlocked):
    """What passed under 4.2.24 on such a Hermes passes; the operator may write ``false`` ahead of an update of Hermes. Any other
    value stays what it was, a finding."""
    for section in (None, {}, {"allow_cross_profile": False}):
        assert _searches(section, defaults, unlocked) == [], section
    for value in (True, "false", 0, None, "", "${X}"):
        assert paths(_searches({"allow_cross_profile": value}, defaults, unlocked)) == [(SEARCH, REQUIRED)], value


@pytest.mark.parametrize("defaults", [*HAS_IT, None, *HAS_IT_NOT], ids=repr)
def test_the_finding_says_what_an_apply_does_there_on_the_running_hermes(defaults):
    """Red on 4.2.25: "an apply writes it" on every Hermes, also where it leaves the line alone, and where something that is no
    block of settings stands above the line, which an apply does not replace."""
    by_hand = f"`hermes -p <profile> config set {SEARCH} false`"
    has_it = defaults is None or defaults in HAS_IT
    for value in (True, 0, "false", None):
        (found,) = _searches({"allow_cross_profile": value}, defaults)
        assert found.text.endswith(f"; an apply writes it, and so does {by_hand}" if has_it else
                                   "; the running Hermes does not have this setting, so an apply leaves it as it is, unless an "
                                   f"earlier one wrote it: take the line out, or set it with {by_hand}"), found.text
    block, there = " (not while session_search is no block of settings: an apply does not replace it, so take it out first)", []
    for section in (False, 0, 7, "", "off", [], ["a"]):
        found = {f.path: f.text for f in _searches(section, defaults)}
        there.append(SEARCH in found)
        assert "session_search" in found and (not has_it or found[SEARCH].endswith(by_hand + block)), (section, found)
    assert set(there) == {has_it}
    assert not any("not while" in f.text for section in (None, {}) for f in _searches(section, defaults))
    assert "apply" not in allowed.why(SEARCH, REQUIRED)            # the configuration as Hermes loads it: an apply wrote the file


@pytest.mark.parametrize("path", [p for p in allowed.REQUIRED_VALUES], ids=".".join)
def test_no_finding_promises_a_value_below_something_an_apply_does_not_replace(path):
    config = {**base(hermes=None), path[0]: "a text"}
    context = Context(workspace=WS, toolsets_off=frozenset({"web"}), defaults=None)
    found = {f.keys: f.text for f in findings(config, context=context)}
    assert f"(not while {path[0]} is no block of settings: an apply does not replace it" in found[path], found
    assert sum("not while" in text for text in found.values()) == sum(p[0] == path[0] for p in allowed.REQUIRED_VALUES)


def test_the_plugin_writes_the_setting_only_where_hermes_has_it():
    for defaults in (*HAS_IT, None):
        assert allowed.required_values(WS, defaults) == {**allowed.required_values(WS), SEARCH: False,
                                                         **({LOGINS: False} if defaults is None else {})}, defaults
    for defaults in HAS_IT_NOT:
        assert allowed.required_values(WS, defaults) == allowed.required_values(WS) and SEARCH not in allowed.required_values(WS)
        # what the plugin wrote before it writes on any Hermes; what somebody else wrote there makes no difference
        assert allowed.required_values(WS, defaults, {SEARCH: {}, "model.default": {}}) == {**allowed.required_values(WS), SEARCH: False}
        assert allowed.required_values(WS, defaults, ["session_search"]) == allowed.required_values(WS)
    known = [path for path, spec in allowed.REQUIRED_VALUES.items() if spec.where_known]
    assert known == [("session_search", "allow_cross_profile"), ("auth", "inherit_default_logins")]     # the others: on every Hermes
    assert "set by the plugin" in allowed.unlock_problem(SEARCH)


def test_another_key_or_no_block_at_the_session_search_is_a_finding():
    for defaults in (HAS_IT[0], {}):
        found = _searches({"allow_cross_profile": False, "something_new": True}, defaults)
        assert paths(found) == [("session_search.something_new", UNCLASSIFIED)], found
        for value in (False, "", [], "off"):
            assert ("session_search", LOCKED) in paths(_searches(value, defaults, ["session_search"])), value


@pytest.mark.parametrize("value", [True, False, None, "", "false", 0, {}, []], ids=repr)
def test_how_requests_to_a_chatgpt_login_are_carried_is_open(value):
    """``agent.codex_websocket`` (Hermes main 208d79e96c) as ``agent.codex_request_compression`` beside it: no value chooses an
    address, a file, a command or a tool. A reference is a finding there as everywhere."""
    assert findings(base(agent={"codex_websocket": value}), context=CTX) == []
    assert paths(findings(base(agent={"codex_websocket": "${X}"}), context=CTX)) == [("agent.codex_websocket", LOCKED)]


@pytest.mark.parametrize("value", [True, "true", 1, "yes"])
@pytest.mark.parametrize("unlocked", [[], ["voice.grok_live.discord"], ["voice.grok_live"], ["voice"]])
def test_grok_voice_in_discord_voice_channels_is_locked(value, unlocked):
    """``voice.grok_live.discord`` (Hermes 1.0.3): on, a ``/voice join`` routed to the profile starts a live voice
    model in the voice channel that answers the speakers itself, outside Hermes' turns and the plugin's checks. Only
    off passes, and no entry of the operator opens it."""
    assert classify("voice.grok_live.discord") == LOCKED
    assert "locked" in allowed.unlock_problem("voice.grok_live.discord")
    found = findings(base(voice={"grok_live": {"discord": value}}), context=CTX, unlocked=unlocked)
    assert paths(found) == [("voice.grok_live.discord", LOCKED)] and "outside Hermes' turns" in found[0].text
    for off in (False, None, ""):
        assert findings(base(voice={"grok_live": {"discord": off}}), context=CTX, unlocked=unlocked) == [], off


# Every key of the voice block of Hermes 0.23.2, 1.0.4 to 1.0.6 and main 6e1207a8890
# (tests/contract/hermes_defaults.json), with the keys Hermes' comments name for the live engines (api_key, GPT-Live's
# base_url).
VOICE_KEYS = (
    "auto_tts auto_tts_mode barge_in barge_in_grace_seconds barge_in_threshold_multiplier beep_enabled beep_volume "
    "client_direct concise_responses endpoint_max_ms endpoint_ms greeting input_device instructions "
    "max_recording_seconds output_device record_key silence_duration silence_threshold stop_phrases streaming_stt "
    "submit_mode thinking_sound voice_chat_mode "
    "gpt_live.auth gpt_live.model gpt_live.voice gpt_live.instructions gpt_live.api_key gpt_live.base_url "
    "grok_live.auth grok_live.model grok_live.voice grok_live.instructions grok_live.api_key grok_live.full_duplex "
    "grok_live.idle_pause_seconds grok_live.require_wake_name grok_live.wake_names grok_live.discord_text_mirror "
    "gemini_live.model gemini_live.voice gemini_live.instructions gemini_live.google_search "
    "gemini_live.turn_detection gemini_live.api_key "
    "elevenlabs_live.model elevenlabs_live.voice elevenlabs_live.instructions elevenlabs_live.api_key").split()


@pytest.mark.parametrize("key", VOICE_KEYS)
def test_the_voice_keys_hermes_has_are_allowed_one_by_one(key):
    assert classify(f"voice.{key}") == ALLOWED


@pytest.mark.parametrize("path", ["voice.brand_new", "voice.grok_live.brand_new", "voice.gemini_live.discord",
                                  "voice.gpt_live.discord", "voice.elevenlabs_live.base_url"])
def test_a_voice_key_hermes_adds_is_not_classified(path):
    """The voice block is read key by key: a key Hermes adds there, also below a live engine, is a finding until it is
    read (the operator may allow it), not allowed by the block."""
    assert classify(path) == UNCLASSIFIED
    leaf = path.split(".")
    config = base(voice={leaf[1]: {leaf[2]: True}} if len(leaf) == 3 else {leaf[1]: True})
    assert paths(findings(config, context=CTX)) == [(path, UNCLASSIFIED)]
    assert findings(config, context=CTX, unlocked=[path]) == []


# ── a mapping where Hermes reads one value (review of 4.2.3): read whole, like a list ───────────────────────

def _at(path: str, value) -> dict:
    """``base()`` with ``value`` at the dotted ``path``."""
    config = base()
    node = config
    parts = path.split(".")
    for part in parts[:-1]:
        node = node.setdefault(part, {})
    node[parts[-1]] = value
    return config


# Locked switches, each read by Hermes as one value (lines at Hermes main 6e1207a8890): with ``is_truthy_value``
# (utils/env.py:11-17, ``bool(value)`` for anything but text and None), ``bool()`` or truthiness, so a non-empty
# mapping or list is on there whatever it holds. The last three groups are switches inside a locked block.
LOCKED_SWITCHES = [
    "voice.grok_live.discord",                                    # speech/voice/grok_live_client.py:118
    "skills.inline_shell",                                        # agent/skill_preprocessing.py:157
    "security.allow_private_urls", "browser.allow_private_urls",  # utils/url_safety.py:175-178
    "hooks_auto_accept",                                          # agent/shell_hooks.py:827-828
    "discord.enabled", "telegram.enabled",                        # gateway/config.py:156-160,570
    "platforms.telegram.enabled", "gateway.platforms.telegram.enabled", "gateway.telegram.enabled",
    "secrets.onepassword.enabled", "secrets.bitwarden.enabled",   # agent/secret_sources/base.py:168
    "plugins.entries.ctx_discord_policy.allow_tool_override",     # hermes_cli/plugin_capabilities.py:_legacy_gate_set
    "plugins.entries.ctx_discord_policy.allow_platform_actions",
    "plugins.entries.ctx_discord_policy.llm.allow_model_override",
]
MAPPINGS = [{"enabled": False}, {"x": None}, {"x": {}}, {"x": {"y": ""}}, {"x": {"y": {"z": False}}}, {"x": []}]
# Every other value but false and null: what Hermes reads as on (a number other than 0, a non-empty list, the texts
# is_truthy_value takes in any case and with blanks, and any text for bool()), and, as before, 0 and texts the check
# does not interpret.
SET = [True, 1, 2, -1, 0.5, 0, "1", "yes", "on", "true", " TRUE ", "Yes", " On\n", "false", "0", "no", "off",
       [0], [""], [None], [False], [{}]]


@pytest.mark.parametrize("value", MAPPINGS, ids=repr)
@pytest.mark.parametrize("path", LOCKED_SWITCHES)
def test_a_mapping_at_a_locked_switch_is_a_finding_there(path, value):
    """Hermes reads the switch as one value, and a non-empty mapping is on there whatever it holds
    (``voice.grok_live.discord: {enabled: false}`` starts Grok Voice in a voice channel). The check reads it whole,
    as it reads a list, and reports the switch itself; no entry of the operator opens it."""
    found = findings(_at(path, value), context=CTX)
    assert paths(found) == [(path, LOCKED)], found
    assert "to a mapping, which Hermes reads as one value there" in found[0].text
    assert findings(_at(path, value), context=CTX, unlocked=[path, path.split(".")[0]]) == found


@pytest.mark.parametrize("value", SET, ids=repr)
@pytest.mark.parametrize("path", LOCKED_SWITCHES)
def test_every_other_value_at_a_locked_switch_but_false_and_null_is_a_finding(path, value):
    assert paths(findings(_at(path, value), context=CTX)) == [(path, LOCKED)]


@pytest.mark.parametrize("value", [False, None])
@pytest.mark.parametrize("path", LOCKED_SWITCHES)
def test_false_and_null_at_a_locked_switch_pass(path, value):
    assert findings(_at(path, value), context=CTX) == []


# Locked texts, numbers and lists Hermes reads as one value, and what it makes of a mapping there.
LOCKED_VALUES = [
    # str() of the mapping, minted through a shell: a key that closes the quoting runs its command
    # (hermes_cli/auth_declared_providers.py:90, agent/command_token_source.py:60)
    ("providers.corp.key_cmd", {"\"x'; touch marker; #": None}),
    ("plugins.host.launcher", {"/usr/bin/sandbox-run": None}),    # its keys are the argv prefix (_launcher_in)
    ("model.codex_bin", {"x": None}), ("gateway.api_port", {"x": 0}), ("gateway.proxy_url", {"x": None}),
    ("gateway.media_delivery_allow_dirs", {"/srv": None}), ("security.fake_ip_ranges", {"10.0.0.0/8": None}),
    ("skills.external_dirs", {"/srv/skills": None}), ("skills.create_dir", {"x": None}),
    ("skills.trusted_project_dirs", {"/srv": None}), ("telegram.token", {"x": None}),
    ("hooks.pre_llm_call", {"command": None}), ("hooks.outbound", {"url": None}),
    ("plugins.mcp_tools.worker.enabled", {"x": None}), ("plugins.mcp_tools.worker.include", {"a": None}),
    ("stt.providers.mine.command", {"x": None}), ("secrets.mine.command", {"x": None}),
    ("plugins.entries.ctx_discord_policy.granted_capabilities", {"tools.override": None}),
    ("plugins.entries.ctx_discord_policy.fork_tools", {"terminal": None}),
    ("plugins.entries.ctx_discord_policy.mcp_allowlist", {"x": None}),
    ("plugins.entries.ctx_discord_policy.allow_gateway_injection", {"x": None}),
    # a skill's variable at any depth: its keys reach the skill's message as text (agent/skill_commands.py:227-241)
    ("skills.config.wiki", {"/srv/private-notes": None}),
]


@pytest.mark.parametrize("path, value", LOCKED_VALUES)
def test_a_mapping_where_hermes_reads_a_locked_text_number_or_list_is_a_finding_there(path, value):
    """Not a switch, but one value all the same: a mapping there is no block of settings, and its keys can be what
    Hermes reads (a launcher's argv, a command's text). Read whole, as a list is."""
    assert paths(findings(_at(path, value), context=CTX)) == [(path, LOCKED)]


@pytest.mark.parametrize("extra", [
    {"hooks": {"output_spill": {"enabled": True, "max_chars": 4000}, "pre_llm_call": [], "outbound": None}},
    {"secrets": {"bitwarden": {"enabled": False, "encrypted_cache": {"enabled": False}},
                 "onepassword": {"enabled": False, "env": {"X": None}}}},
    {"platforms": {"telegram": {"enabled": False, "token": None, "extra": {"x": None},
                                "channel_overrides": {"1": {"model": None}}, "home_channel": {"chat_id": None}}}},
    {"gateway": {"platforms": {"telegram": {"enabled": False, "extra": {"x": None}}},
                 "telegram": {"enabled": False, "extra": {"x": None}, "channel_overrides": {"1": {"model": None}}}}},
    {"plugins": {"host": {"launcher": []}, "mcp_tools": {"worker": {"enabled": False, "include": []}},
                 "entries": {"ctx_discord_policy": {"llm": {"allow_model_override": False}}}}},
    {"skills": {"config": {"wiki_path": None, "notes": ""}}},
    {"stt": {"providers": {"mine": {"type": None, "command": ""}}},
     "tts": {"providers": {"mine": {"command": None}}}},
])
def test_blocks_hermes_reads_below_a_locked_rule_are_still_read_key_by_key(extra):
    """Where Hermes reads a block of settings below a locked rule (``Rule.blocks``), the check goes on key by key:
    a block that sets nothing passes, as before."""
    assert findings(base(**extra), context=CTX) == []


@pytest.mark.parametrize("extra, path", [
    ({"secrets": {"bitwarden": {"encrypted_cache": {"enabled": True}}}}, "secrets.bitwarden.encrypted_cache.enabled"),
    ({"skills": {"config": {"wiki_path": "~/wiki"}}}, "skills.config.wiki_path"),
    ({"platforms": {"telegram": {"channel_overrides": {"1": {"model": "m"}}}}},
     "platforms.telegram.channel_overrides.1.model"),
    ({"hooks": {"output_spill": {"directory": "/srv"}}}, "hooks.output_spill.directory"),
])
def test_a_value_set_inside_a_block_below_a_locked_rule_is_reported_where_it_is(extra, path):
    assert paths(findings(base(**extra), context=CTX)) == [(path, LOCKED)]


def test_every_rule_below_a_locked_rule_lies_in_a_block_of_it():
    """A rule below a locked one names a key Hermes reads inside a block (``hooks.output_spill.enabled``): every node
    from the locked rule's down to that key's parent is a block of the locked rule, or the check would read the
    mapping there whole and never reach the rule."""
    every = allowed.RULES + allowed._platform_rules(allowed.PLATFORMS)
    for lock in (r for r in every if r.cls == LOCKED):
        for rule in every:
            below = len(rule.pattern) > len(lock.pattern) and allowed._matches(lock.pattern, rule.pattern, False)
            for size in range(len(lock.pattern), len(rule.pattern)) if below else ():
                assert lock.reads_block_at(rule.pattern[:size]), (lock.pattern, rule.pattern)


def test_every_mapping_hermes_defaults_hold_below_a_locked_rule_is_a_block_of_it():
    """Hermes' own ``DEFAULT_CONFIG`` (every version the allowlist was checked against): where it holds a mapping below
    a locked rule (``secrets.bitwarden.encrypted_cache``), the check reads that mapping key by key, so a block Hermes
    writes with nothing set passes."""
    import json
    from pathlib import Path

    reviewed = Path(__file__).resolve().parents[1] / "contract" / "hermes_defaults.json"
    rules = allowed.rules_for()
    blocks = 0
    for path in json.loads(reviewed.read_text(encoding="utf-8"))["defaults"]:
        parts = tuple(path.split("."))
        for size in range(1, len(parts)):
            rule = rules.best(parts[:size])
            if rule is not None and rule.cls == LOCKED:
                assert rule.reads_block_at(parts[:size]), path
                blocks += 1
    assert blocks                                      # secrets, plugins.host, gateway.api_server


def test_the_legacy_spelling_of_allow_private_urls_is_locked_like_the_key():
    """Hermes reads ``browser.allow_private_urls`` as ``security.allow_private_urls`` when the latter is not on
    (``utils/url_safety.py:159-181``, the profile's own keys): either one lets the gateway fetch private addresses
    for the profile. The rest of ``browser`` stays allowed."""
    assert classify("browser.allow_private_urls") == LOCKED and classify("browser.cdp_url") == ALLOWED
    assert "locked" in allowed.unlock_problem("browser.allow_private_urls")
    found = findings(base(browser={"allow_private_urls": True, "engine": "auto"}), context=CTX,
                     unlocked=["browser", "browser.allow_private_urls"])
    assert paths(found) == [("browser.allow_private_urls", LOCKED)] and "private addresses" in found[0].text
    assert findings(base(browser={"allow_private_urls": False, "engine": "auto"}), context=CTX) == []


@pytest.mark.parametrize("key", ["auto_local_for_private_urls", "camofox", "camofox.anything", "cdp_url",
                                 "chromium_args", "cloud_provider", "command_timeout", "dialog_policy",
                                 "dialog_timeout_s", "engine", "executable_path", "headed", "inactivity_timeout",
                                 "real_profile_autoclose", "real_profile_browser", "real_profile_pin", "use_gateway",
                                 "use_real_profile", "user_data_dir"])
def test_the_browser_keys_hermes_reads_in_its_browser_tools_are_allowed_one_by_one(key):
    """``browser`` is read key by key, as ``voice`` is: besides the locked ``allow_private_urls`` Hermes reads its keys
    in the sessions of its browser tools, the CLI and the dashboard (every key of the block in Hermes 0.23.2, 1.0.4 to
    1.0.6 and main, with ``cloud_provider`` and ``use_gateway``, which Hermes reads without a default)."""
    assert classify(f"browser.{key}") == ALLOWED


@pytest.mark.parametrize("value", ["", None, "brave", "no-browser", [], ["chrome"], {}, {"chrome": 1}, True],
                         ids=["empty", "null", "brave", "unknown", "empty_list", "list", "empty_mapping", "mapping", "true"])
def test_the_choice_of_a_browser_is_no_finding_and_opens_nothing_beside_it(value):
    """``browser.real_profile_browser`` (Hermes main ccf7a54a5d31): Hermes takes a name it knows, refuses one it does not
    and reads anything that is no text as the system's browser: in a session only while ``use_real_profile`` is on and a
    browser tool runs, else for the operator's own command line, Desktop app and dashboard. Red on 4.2.11: every value
    was a finding, Hermes' own default included."""
    assert findings(base(browser={"real_profile_browser": value}), context=CTX) == []
    found = findings(base(browser={"real_profile_browser": value, "allow_private_urls": True}), context=CTX)
    assert paths(found) == [("browser.allow_private_urls", LOCKED)]


@pytest.mark.parametrize("value", [True, False, None, "", "false", 0, 1, [], [False], {}, {"a": 1}, float("inf")], ids=repr)
def test_how_missed_text_is_kept_for_the_dashboard_is_no_finding_and_opens_nothing_beside_it(value):
    """``dashboard.replay_coalesce_deltas`` (Hermes main 03c5a0cdb689): Hermes takes ``false`` as off and anything else as on,
    for the clients of the dashboard's server, which a member's turn is not (tests/contract/test_member_profile_reach.py)."""
    assert classify("dashboard.replay_coalesce_deltas") == ALLOWED
    assert findings(base(dashboard={"replay_coalesce_deltas": value}), context=CTX) == []
    without = base(dashboard={"replay_coalesce_deltas": value})
    del without["platform_toolsets"]
    assert paths(findings(without, context=CTX)) == [("platform_toolsets.discord", REQUIRED)]


@pytest.mark.parametrize("value", [0, None, "", 40, -1, "7", 0.5, "$5", True, [], [5], {}, {"a": 1}, "inf"], ids=repr)
@pytest.mark.parametrize("key", ["max_tasks_per_call", "max_cost_usd_per_call"])
def test_the_limits_of_a_delegation_call_are_no_finding_and_open_nothing_beside_them(key, value):
    """``delegation.max_tasks_per_call`` and ``max_cost_usd_per_call`` (Hermes main ce69b19d5a11): a member's turn has no
    delegate_task (tests/contract/test_member_profile_reach.py), so no value of them counts, and no value of them takes the
    two lists away that keep the tool out."""
    assert classify(f"delegation.{key}") == ALLOWED
    assert findings(base(delegation={key: value}), context=CTX) == []
    without = base(delegation={key: value})
    del without["platform_toolsets"]
    assert paths(findings(without, context=CTX)) == [("platform_toolsets.discord", REQUIRED)]


@pytest.mark.parametrize("key", ["max_concurrent_children", "max_tasks_per_call", "max_cost_usd_per_call", "max_spawn_depth"])
def test_an_infinite_number_in_the_delegation_block_is_refused(key):
    """Hermes' ``int()`` fails on it with an ``OverflowError`` nothing catches: with ``max_concurrent_children: .inf`` in
    each round of a member's tool calls. Red on 4.2.12: each passed."""
    for value in (float("inf"), float("-inf")):
        found = findings(base(delegation={key: value}), context=CTX, unlocked=["delegation"])
        assert paths(found) == [(f"delegation.{key}", LOCKED)] and "infinite" in found[0].text
        assert "remove the key" in found[0].text


@pytest.mark.parametrize("value, refused", [(2, True), ("2", True), (3.5, True), (99, True), (1, False), (0, False), (-1, False),
                                            (1.9, False), (True, False), ("many", False), (None, False), ("", False),
                                            ([2], False), ({"a": 2}, False)], ids=repr)
def test_more_than_one_level_of_subagents_is_refused(value, refused):
    """``delegation.max_spawn_depth`` as Hermes reads it (``int()``, 1 for what is no number). Red on 4.2.12: each passed."""
    found = findings(base(delegation={"max_spawn_depth": value}), context=CTX, unlocked=["delegation.max_spawn_depth"])
    assert paths(found) == ([("delegation.max_spawn_depth", LOCKED)] if refused else [])
    assert all("remove the key, or set it to 1" in f.text for f in found)


def test_a_browser_key_hermes_adds_is_not_classified():
    assert classify("browser") == UNCLASSIFIED and classify("browser.brand_new") == UNCLASSIFIED
    found = findings(base(browser={"brand_new": True, "headed": True}), context=CTX)
    assert paths(found) == [("browser.brand_new", UNCLASSIFIED)]
    assert findings(base(browser={"brand_new": True}), context=CTX, unlocked=["browser.brand_new"]) == []


# ── 4.2.4: every platform Hermes takes, by any key it reads; features that left Hermes' core ─────────────

# Platforms that bundled platform plugins add and platforms that left core, and the manifest names Hermes reads as a
# directory's platform (``Platform._missing_``; Hermes 0.23.2, 1.0.4 to 1.0.6, main 6e1207a8890).
NEW_PLATFORM_NAMES = ["a2a", "buzz", "google_chat", "homeassistant", "irc", "line", "ntfy", "photon", "raft", "simplex",
                      "teams", "yuanbao", "irc-platform", "discord-platform", "weixin-platform", "yuanbao-platform"]


@pytest.mark.parametrize("name", NEW_PLATFORM_NAMES)
def test_a_platform_bundled_plugins_add_cannot_be_switched_on_whatever_the_operator_allows(name):
    """Before 4.2.4 the check took its platform names from Hermes' ``Platform`` members, which on Hermes 1.0 lack
    every bundled platform plugin: ``irc.enabled`` was not classified, and an operator's entry let it through."""
    unlocked = [name, f"{name}.enabled", f"gateway.{name}"]
    found = findings(base(**{name: {"enabled": True}, "gateway": {name: {"enabled": True}}}), context=CTX,
                     unlocked=unlocked)
    assert paths(found) == sorted([(f"gateway.{name}.enabled", LOCKED), (f"{name}.enabled", LOCKED)]), found
    assert allowed.unlock_problem(f"{name}.enabled") and allowed.unlock_problem(f"gateway.{name}")


@pytest.mark.parametrize("key", ["Discord", " discord ", "DISCORD", "Irc-Platform", "TEAMS"])
def test_a_gateway_platform_key_is_read_as_hermes_compares_it(key):
    """``merge_platform_sections`` takes ``gateway.<key>`` when ``Platform(key)`` resolves, stripped and lower case,
    a manifest name for its directory's platform: ``gateway.Discord: {enabled: true}`` switches Discord on in the
    profile (executed on Hermes main, ``tests/contract/test_member_profile_reach.py``)."""
    found = findings(base(gateway={key: {"enabled": True}}), context=CTX, unlocked=[f"gateway.{key}", "gateway"])
    assert paths(found) == [(f"gateway.{key}.enabled", LOCKED)], found
    assert classify(f"gateway.{key}") == LOCKED and allowed.unlock_problem(f"gateway.{key}")


@pytest.mark.parametrize("block", [{"enabled": True}, {"server": "irc.invalid", "channel": "#x"}, {"token": "t"}])
def test_a_gateway_key_no_rule_knows_that_holds_settings_is_locked_as_a_platforms_block(block):
    """``gateway.<name>`` with settings is the block of the platform ``<name>`` whenever a plugin registers that name,
    also one the check does not know: locked, whatever the operator allows. Empty, it is a key no rule reads (4.2.7), which
    the operator may allow."""
    found = findings(base(gateway={"xmpp": block}), context=CTX, unlocked=["gateway.xmpp", "gateway"])
    assert paths(found) == [("gateway.xmpp", LOCKED)] and "platform" in found[0].text, found
    assert paths(findings(base(gateway={"xmpp": {}}), context=CTX)) == [("gateway.xmpp", UNCLASSIFIED)]


def test_gateway_settings_that_are_no_platform_block_keep_their_class():
    """Hermes' own gateway settings: a value that is no mapping stays not classified (an operator's entry allows it),
    and so do the deliberately unclassified ones, mapping or not."""
    assert paths(findings(base(gateway={"brand_new": 5}), context=CTX)) == [("gateway.brand_new", UNCLASSIFIED)]
    assert findings(base(gateway={"brand_new": 5}), context=CTX, unlocked=["gateway.brand_new"]) == []
    for name in ("bot_loop_guard", "stt", "streaming", "max_concurrent_sessions"):     # the last three: bridged
        block = base(gateway={name: {"enabled": True}})
        assert paths(findings(block, context=CTX)) == [(f"gateway.{name}.enabled", UNCLASSIFIED)], name
        assert findings(block, context=CTX, unlocked=[f"gateway.{name}"]) == [], name


def test_a_top_level_block_no_rule_knows_cannot_switch_on_or_carry_a_token():
    """A top-level key no rule knows may be the block of a platform a plugin registers that the check does not know:
    its ``enabled``, ``token`` and ``api_key`` (fields Hermes reads into ``PlatformConfig``) are locked as a platform's
    are; its other keys stay not classified."""
    config = base(xmpp={"enabled": True, "token": "SECRET-TOKEN", "api_key": "SECRET-TOKEN", "server": "s"})
    found = findings(config, context=CTX, unlocked=["xmpp"])
    assert paths(found) == [("xmpp.api_key", LOCKED), ("xmpp.enabled", LOCKED), ("xmpp.token", LOCKED)], found
    assert not any("SECRET-TOKEN" in f.text for f in found)
    assert findings(base(xmpp={"enabled": False, "server": "s"}), context=CTX, unlocked=["xmpp"]) == []
    assert classify("xmpp.server") == UNCLASSIFIED and classify("cron.enabled") == UNCLASSIFIED


@pytest.mark.parametrize("name, block", [
    ("teams", {"client_id": "a", "client_secret": "b", "tenant_id": "c"}),     # is_connected: credentials alone
    ("irc", {"server": "irc.invalid", "channel": "#x"}),
    ("slack", {"reply_in_thread": True}),
    ("newchat", {"server": "s"}),
])
def test_a_platform_block_holds_only_reviewed_settings(name, block):
    """Hermes enables a platform plugin whose adapter finds its credentials in the platform's block, without
    ``enabled`` or a token (``gateway/config_env.py:_enable_plugin_platform``, ``is_connected``; Teams executed on
    Hermes main): every key of a platform block the check has not reviewed is locked, whatever the operator allows."""
    context = Context(workspace=WS, platforms=frozenset({"newchat"}))
    found = findings(base(**{name: block}), context=context, unlocked=[name] + [f"{name}.{k}" for k in block])
    assert paths(found) == sorted((f"{name}.{k}", LOCKED) for k in block), found


@pytest.mark.parametrize("extra", [
    {"discord": {"require_mention": True, "voice_fx": {"enabled": True}, "channel_prompts": {"1": "be brief"}}},
    {"slack": {"require_mention": True, "allowed_channels": "C1"}, "telegram": {"extra": {"rich_messages": True}}},
    {"whatsapp": {}, "irc": {"enabled": False, "channel_overrides": {"#x": {"model": "m"}}}},
])
def test_the_reviewed_settings_of_a_platform_block_stay_allowed(extra):
    assert findings(base(**extra), context=CTX) == []


# The toolsets Hermes main cfa7979e4503 counts as use of a feature that left its core, with the platform whose own row
# does not count (executed: tests/contract/test_config_keys.py).
LEFT_CORE_TOOLSET_ROWS = [("spotify", ""), ("homeassistant", "homeassistant"), ("hermes-homeassistant", "homeassistant"),
                          ("yuanbao", "yuanbao"), ("hermes-yuanbao", "yuanbao"), ("hermes-qqbot", "qqbot"),
                          ("hermes-dingtalk", "dingtalk"), ("feishu_doc", "feishu"), ("feishu_drive", "feishu"),
                          ("hermes-feishu", "feishu"), ("hermes-raft", "raft"), ("hermes-simplex", "simplex"),
                          ("hermes-sms", "sms"), ("hermes-irc", "irc")]
# Those of a platform that Hermes' core still ships in 0.23.2 to 1.1.2.
LATER_ROWS = LEFT_CORE_TOOLSET_ROWS[-4:]


@pytest.mark.parametrize("name, row", LEFT_CORE_TOOLSET_ROWS)
def test_a_toolset_hermes_reads_as_use_of_a_left_core_feature_is_refused(name, row):
    """Hermes counts a home as using a feature that left its core when one of the feature's toolsets is selected in
    a row of ``platform_toolsets`` other than the feature's own platform's, or in the top-level ``toolsets``, and
    installs the feature's plugin into the home by itself (``hermes_cli/left_core_migration``)."""
    for config, path in ((base(platform_toolsets={"telegram": ["web", name]}), "platform_toolsets.telegram"),
                         (base(platform_toolsets={"telegram": f'["web", "{name}"]'}), "platform_toolsets.telegram"),
                         (base(toolsets=["web", name]), "toolsets")):
        found = findings(config, context=CTX, unlocked=[path, path.split(".")[0]])
        assert paths(found) == [(path, LOCKED)] and name in found[0].text, (path, found)
    if row:
        assert findings(base(platform_toolsets={row: [name]}), context=CTX) == []     # its own platform's row


@pytest.mark.parametrize("name, row", [*LATER_ROWS, ("hermes-teams", "teams")])
def test_a_toolset_of_a_platform_hermes_core_still_ships_is_refused_only_where_the_platform_left_it(name, row):
    """The running Hermes' own rows decide (``Context.left_core``): where its core ships the platform, the name is one of its
    own toolsets and the profile passes as before; where the platform left it, or Hermes cannot say (None), it is refused."""
    others = frozenset({"qqbot", "dingtalk", "raft", "simplex", "sms", "irc", "teams"} - {row})
    for left_core, refused in ((frozenset(), False), (others, False), (others | {row}, True), (None, True)):
        context = Context(workspace=WS, left_core=left_core)
        for config, path in ((base(platform_toolsets={"telegram": ["web", name]}), "platform_toolsets.telegram"),
                             (base(platform_toolsets={"telegram": f'["web", "{name}"]'}), "platform_toolsets.telegram"),
                             (base(toolsets=[name]), "toolsets")):
            found = findings(config, context=context, unlocked=[path, path.split(".")[0]])
            assert paths(found) == ([(path, LOCKED)] if refused else []), (left_core, path, found)
        assert findings(base(platform_toolsets={row: [name]}), context=context) == []


def test_the_running_hermes_names_the_platforms_whose_toolset_is_refused_also_one_this_plugin_does_not_know():
    """``hermes-<platform>`` of a platform in ``Context.left_core`` is refused by what that Hermes says, a platform no list here
    names too; one Hermes does not count (``allowed.LEFT_CORE_NOT_COUNTED``) and any other toolset pass."""
    context = Context(workspace=WS, left_core=frozenset({"newcomer", "wecom", "wecom_callback", "weixin"}))
    for name, refused in (("hermes-newcomer", True), (" Hermes-Newcomer", True), ("newcomer", False), ("hermes-other", False),
                          ("hermes-cli", False), ("hermes-wecom", False), ("hermes-wecom_callback", False), ("hermes-weixin", False)):
        for config, path in ((base(platform_toolsets={"cli": [name]}), "platform_toolsets.cli"), (base(toolsets=[name]), "toolsets")):
            found = findings(config, context=context, unlocked=[path, path.split(".")[0]])
            assert paths(found) == ([(path, LOCKED)] if refused else []), (name, found)
    assert findings(base(platform_toolsets={"newcomer": ["hermes-newcomer"]}), context=context) == []
    unknown = Context(workspace=WS, left_core=None)                                 # any name of that form but the CLI's
    for name, refused in (("hermes-cli", False), ("web", False), ("newcomer", False), ("hermes-newcomer", True), ("hermes-weixin", True)):
        assert paths(findings(base(toolsets=[name]), context=unknown)) == ([("toolsets", LOCKED)] if refused else []), name


@pytest.mark.parametrize("name, row", LEFT_CORE_TOOLSET_ROWS[:-4])
def test_a_toolset_refused_before_is_refused_whatever_left_the_running_hermes_core(name, row):
    for left_core in (frozenset(), frozenset({"sms"}), None):
        found = findings(base(toolsets=[name]), context=Context(workspace=WS, left_core=left_core), unlocked=["toolsets"])
        assert paths(found) == [("toolsets", LOCKED)], (left_core, found)


# Text Hermes reads as a list of toolsets (hermes_cli/toolset_validation.py:parse_platform_toolsets_value, 1.0.4 to
# main: ast.literal_eval of text starting with "["): adjacent literals are joined, escapes decoded.
SPOTIFY_AS_HERMES_READS_IT = ['["spot" "ify"]', r'["\x73potify"]', r'["\u0073potify"]', "['spot' 'ify', 'web']",
                              '[u"spotify"]', '["""spotify"""]', ' ["spot" "ify"]', '\n\t["spot" "ify"] ']


@pytest.mark.parametrize("text", SPOTIFY_AS_HERMES_READS_IT)
def test_a_toolset_list_saved_as_text_is_read_as_hermes_reads_it(text):
    """Hermes counts ``platform_toolsets.telegram: '["spot" "ify"]'`` (and the escaped spellings) as Spotify selected,
    use of a feature that left its core; the check reads the text the same way and refuses it, whatever the operator
    allows (red before: the name-like parts were "spot" and "ify", "x73potify", "u0073potify": no finding)."""
    import ast

    assert "spotify" in ast.literal_eval(text.strip())          # what Hermes' parser reads (it strips the text)
    config = base(platform_toolsets={"telegram": text})
    found = findings(config, context=CTX, unlocked=["platform_toolsets.telegram", "platform_toolsets"])
    assert paths(found) == [("platform_toolsets.telegram", LOCKED)] and "spotify" in found[0].text, found


@pytest.mark.parametrize("text, refused", [
    ('["web", "notify"]', False),                               # no name of such a toolset
    ("spotify", True),                                          # Hermes reads no list; every name-like part counts
    ('["spotify"', True),                                       # no literal Hermes parses; the name-like parts count
    ("[" * 1000 + "]" * 1000, False),                           # too deep: Hermes' parser reads no list, no name
    ("[" + "-" * 100000 + "1]", True),                          # Hermes' parser raises (MemoryError): refused whole
])
def test_toolset_text_hermes_reads_no_list_from_is_read_fail_closed(text, refused):
    found = findings(base(platform_toolsets={"telegram": text}), context=CTX,
                     unlocked=["platform_toolsets.telegram", "platform_toolsets"])
    assert paths(found) == ([("platform_toolsets.telegram", LOCKED)] if refused else []), found


def test_toolsets_that_are_no_left_core_feature_pass():
    assert dict(LEFT_CORE_TOOLSET_ROWS[:-4]) == allowed.LEFT_CORE_TOOLSETS
    assert {name: allowed.left_core_toolset(name, None) for name, _row in LEFT_CORE_TOOLSET_ROWS} == dict(LEFT_CORE_TOOLSET_ROWS)
    assert findings(base(platform_toolsets={"telegram": ["web", "terminal"]}, toolsets=["web"]), context=CTX) == []


@pytest.mark.parametrize("value, refused", [("camofox", True), (" CamoFox ", True), ("browserbase", False),
                                            ("", False), (None, False)])
def test_camofox_as_the_browser_provider_is_refused(value, refused):
    """``browser.cloud_provider: camofox`` is what Hermes reads as use of its Camofox backend, which left its core
    (``camofox_in_use``); ``cdp_url`` and ``use_gateway`` only say it is not used, and stay allowed."""
    config = base(browser={"cloud_provider": value, "cdp_url": "http://127.0.0.1:9222", "use_gateway": True})
    found = findings(config, context=CTX, unlocked=["browser", "browser.cloud_provider"])
    assert paths(found) == ([("browser.cloud_provider", LOCKED)] if refused else []), found
    assert classify("browser.cloud_provider") == ALLOWED


@pytest.mark.parametrize("name", ["CAMOFOX_URL", "RAFT_PROFILE", "HASS_TOKEN", "QQ_APP_ID", "WEIXIN_TOKEN",
                                  "YUANBAO_APP_KEY", "FEISHU_APP_ID", "MSGRAPH_WEBHOOK_ENABLED",
                                  "HERMES_ALLOW_PRIVATE_URLS", "HERMES_MEDIA_DELIVERY_STRICT",
                                  "HERMES_MEDIA_TRUST_RECENT_FILES", "HERMES_MEDIA_ALLOW_DIRS",
                                  "HERMES_LOCAL_STT_COMMAND", "HERMES_IGNORE_USER_CONFIG"])
def test_env_names_hermes_reads_as_a_platform_a_left_core_feature_or_a_locked_key_are_locked(name):
    """Not filed under messaging by Hermes main (none for the platforms that left core, CAMOFOX_URL,
    MSGRAPH_WEBHOOK_ENABLED and the env spellings of locked and required keys, a setting for RAFT_PROFILE): before
    4.2.4 each was not classified, and ``env:<NAME>`` let it through."""
    found = allowed.env_findings({name: "x"}, unlocked=[f"env:{name}"])
    assert paths(found) == [(f"env:{name}", LOCKED)], found
    assert "locked" in allowed.unlock_problem(f"env:{name}")


# ── Hermes main after 1.0.8 (77ab3783930, #765): the keys that decide approvals, account detail and the Webapp's
# listener, one decision each, and the three blocks read key by key ──────────────────────────────────────────────

# Every key of approvals, privacy and webapp in tests/contract/hermes_defaults.json (Hermes 0.23.2 to main f1b2c07f9c24)
# but the one that is locked.
APPROVALS_PRIVACY_WEBAPP_KEYS = (
    "approvals.approvers approvals.approvers_only approvals.ask_in_local_turns.browser_exec "
    "approvals.ask_in_local_turns.execute_code approvals.cron_mode approvals.denial_breaker_threshold "
    "approvals.deny approvals.destructive_slash_confirm approvals.discord_prompt_timeout approvals.mcp_reload_confirm "
    "approvals.mode approvals.shared_chat_always approvals.single_query_mode approvals.smart_policy approvals.timeout "
    "approvals.tools approvals.unattended_mode privacy.private_account_usage privacy.redact_pii webapp.enabled "
    "webapp.host webapp.port webapp.public_url").split()


@pytest.mark.parametrize("key", APPROVALS_PRIVACY_WEBAPP_KEYS)
def test_the_approvals_privacy_and_webapp_keys_hermes_has_are_allowed_one_by_one(key):
    assert classify(key) == ALLOWED


@pytest.mark.parametrize("block", ["approvals", "privacy", "webapp"])
def test_a_key_hermes_adds_to_approvals_privacy_or_webapp_is_not_classified(block):
    """A blanket rule allowed each of these blocks before 4.2.6. Hermes main added keys to all three that decide
    approvals, account detail and a listener, so a key Hermes adds there is a finding until it is read; the operator
    may allow it. Red before: the block rule let ``brand_new_knob`` through."""
    assert classify(f"{block}.brand_new_knob") == UNCLASSIFIED
    found = findings(base(**{block: {"brand_new_knob": 1}}), context=CTX)
    assert paths(found) == [(f"{block}.brand_new_knob", UNCLASSIFIED)], found
    assert findings(base(**{block: {"brand_new_knob": 1}}), context=CTX, unlocked=[f"{block}.brand_new_knob"]) == []


@pytest.mark.parametrize("unlocked", [[], ["approvals"], ["approvals.tools"]])
@pytest.mark.parametrize("verb", ["allow", " Allow ", "ALLOW"])
@pytest.mark.parametrize("rule", ["send_message", "policy_channel_history", "mcp_*",
                                  "send_message(target=telegram:*)"])
def test_an_approvals_tools_rule_that_allows_is_refused_whatever_the_operator_allows(rule, verb, unlocked):
    """``approvals.tools`` (Hermes main after 1.0.8): tool rule -> allow, ask or deny. The strictest matching rule
    decides and allow runs a call as one no rule matches (approval/tool_policy.py:206-213,290-302), so allow adds
    nothing today; a member profile's tool rules only ask or deny, an allow is refused, also where a Hermes gives it a
    meaning of its own, and no entry of the operator opens it. Red before: the block rule approvals let it through."""
    assert classify("approvals.tools") == ALLOWED
    found = findings(base(approvals={"tools": {rule: verb}}), context=CTX, unlocked=unlocked)
    assert paths(found) == [(f"approvals.tools.{rule}", LOCKED)], found
    assert "names allow" in found[0].text


@pytest.mark.parametrize("tools", [{}, None, {"policy_channel_history": "deny"}, {"*": "ask"}, {"send_message": " Deny "},
                                   {"send_message(target=telegram:*)": "ASK", "mcp_*": "deny"}])
def test_approvals_tools_rules_that_ask_or_deny_pass(tools):
    """Rules that ask or deny, and no rules at all (``{}``, Hermes' default, or null, which Hermes' merge leaves at that
    default). An empty rule (``{"x": ""}``) stood here until the review of 4.2.6: Hermes refuses every call for it, and
    it is refused now (below)."""
    assert findings(base(approvals={"tools": tools}), context=CTX) == []


@pytest.mark.parametrize("unlocked", [[], ["approvals.tools"]])
@pytest.mark.parametrize("tools, path", [({"x": "trust"}, "approvals.tools.x"), ({"x": False}, "approvals.tools.x"),
                                         ({"x": ["allow"]}, "approvals.tools.x"),
                                         ({"x": {"y": "deny"}}, "approvals.tools.x.y"),
                                         ("deny", "approvals.tools"), (["x"], "approvals.tools")], ids=repr)
def test_every_other_approvals_tools_value_is_refused(tools, path, unlocked):
    """A verb Hermes does not read, or a value that is no mapping of rules to verbs: Hermes refuses every call for it
    today (approval/tool_policy.py:170-204), and a newer Hermes may read it (a verb of its own). Only ask and deny
    pass, whatever the operator allows."""
    found = findings(base(approvals={"tools": tools}), context=CTX, unlocked=unlocked)
    assert paths(found) == [(path, LOCKED)], found
    assert "only ask or deny" in found[0].text


@pytest.mark.parametrize("value", [True, False, None, "false", "no", 0, 1, [], ["x"], {"x": 1}], ids=repr)
@pytest.mark.parametrize("key", ["approvals.shared_chat_always", "privacy.private_account_usage"])
def test_keys_whose_default_is_their_widest_value_pass_with_every_value_by_a_rule_of_their_own(key, value):
    """``approvals.shared_chat_always`` (default true; only false changes anything: it withholds Always,
    approval/gate.py:612-620) and ``privacy.private_account_usage`` (default false; true or any value that is no
    boolean withholds account detail outside the owner's private chat, gateway/slash_commands_status.py:915-941): no
    value opens more than Hermes' default, so every value passes. Each has a rule of its own, the decision the owner
    can change in one place (red before: the block rules approvals and privacy covered them)."""
    rule = allowed.rules_for().best(tuple(key.split(".")))
    assert rule is not None and rule.pattern == tuple(key.split(".")) and rule.cls == ALLOWED, rule
    assert findings(_at(key, value), context=CTX) == []


@pytest.mark.parametrize("unlocked", [[], ["webapp"], ["webapp.isolate_listener"]])
@pytest.mark.parametrize("value", [True, "true", 1, {"on": True}, ["x"]], ids=repr)
def test_the_webapps_isolated_listener_passes_only_as_hermes_default(value, unlocked):
    """``webapp.isolate_listener`` (Hermes main after 1.0.8, default false): true, for a gateway started in the
    profile with the Webapp on, holds the Webapp's socket in an accept process of the gateway's own and makes ``hermes
    update`` stop rather than update while that gateway does not confirm its pause. Only false, an empty value or
    absent passes, the key's class (Hermes' default is false; an empty value keeps the Webapp off in Hermes, which only
    narrows); any other value is refused, also one Hermes refuses as no boolean, as at every locked switch, and no entry
    of the operator opens it. Red before: the block rule webapp let every value through."""
    assert classify("webapp.isolate_listener") == LOCKED
    assert "locked" in allowed.unlock_problem("webapp.isolate_listener")
    found = findings(base(webapp={"enabled": True, "isolate_listener": value}), context=CTX, unlocked=unlocked)
    assert paths(found) == [("webapp.isolate_listener", LOCKED)], found
    for default in (False, None, "", [], {}):            # false, empty or absent: part of the key's class
        assert findings(base(webapp={"enabled": True, "isolate_listener": default}), context=CTX,
                        unlocked=unlocked) == [], default


# ── Hermes main 63e85f945084 after 1.1.2: whether a turn typed into a local session asks for a whole script (4.2.27) ──

LOCAL = "approvals.ask_in_local_turns"
ENTRIES_FOR_LOCAL = [[], ["approvals"], [LOCAL], [f"{LOCAL}.execute_code", f"{LOCAL}.browser_exec"]]


def _local(section, unlocked=()):
    return findings(base(approvals={"mode": "manual", "ask_in_local_turns": section}), context=CTX, unlocked=unlocked)


def test_every_key_of_the_three_blocks_in_the_reviewed_defaults_is_one_named_here():
    reviewed = json.loads((Path(__file__).parents[1] / "contract" / "hermes_defaults.json").read_text(encoding="utf-8"))["defaults"]
    named = {key for key in reviewed if key.startswith(("approvals.", "privacy.", "webapp."))}
    assert named == {*APPROVALS_PRIVACY_WEBAPP_KEYS, "webapp.isolate_listener"}


@pytest.mark.parametrize("tool", ["execute_code", "browser_exec"])
@pytest.mark.parametrize("unlocked", ENTRIES_FOR_LOCAL, ids=len)
def test_whether_a_local_turn_asks_for_a_whole_script_passes_as_a_switch_and_as_nothing_else(tool, unlocked):
    """On only adds a question to the turns somebody types into a local session of the profile, and off is Hermes' default: a
    member's turn has neither tool and reads neither switch (``tests/contract/test_member_profile_reach.py``). So both pass,
    and what is no switch does not, whatever the operator allows. Red before: every value was a finding."""
    for value in (True, False, "true", "Yes", " on ", "1", "false", "No", "off", "0", None, "", [], {}):
        assert _local({tool: value}, unlocked) == [], value
    for value in (1, 0, 2, 1.0, [True], [False], ["true"], {"enabled": True}, {"enabled": False}, {"enabled": None}, "ask",
                  "smart", "y", "true false"):
        (found,) = _local({tool: value}, unlocked)
        assert (found.path, found.kind) == (f"{LOCAL}.{tool}", LOCKED) and not found.unlockable, (value, found)
        assert "only a switch passes there: write true or false, or take the line out" in found.text, (value, found)
    for value in ("${ASK}", "${env:ASK}", "tr${ASK}"):
        assert paths(_local({tool: value}, unlocked)) == [(f"{LOCAL}.{tool}", LOCKED)], value


def test_a_profile_without_the_block_passes_and_both_switches_may_stand_together():
    assert findings(base(approvals={"mode": "manual"}), context=CTX) == []
    for one in (True, False):
        assert _local({"execute_code": one, "browser_exec": not one}) == []


@pytest.mark.parametrize("unlocked", ENTRIES_FOR_LOCAL, ids=len)
def test_the_block_of_local_turns_passes_as_a_block_of_settings_or_as_nothing(unlocked):
    """Hermes puts any other value in place of both defaults, and reads neither switch in it."""
    for section in (None, {}):
        assert _local(section, unlocked) == [], section
    for section in (True, False, "true", "", "${ASK}", 1, 0, [], ["execute_code"]):
        (found,) = _local(section, unlocked)
        assert (found.path, found.kind) == (LOCAL, LOCKED) and not found.unlockable, (section, found)
        assert "only a block of settings or null passes" in found.text, (section, found)


@pytest.mark.parametrize("value", [True, False, None, "", [], {}, {"deeper": True}], ids=repr)
@pytest.mark.parametrize("tool", ["terminal", "Execute_Code", "execute_code ", "*"])
def test_a_tool_hermes_adds_to_the_block_of_local_turns_is_a_finding(tool, value):
    """The block is read key by key: Hermes knows two tools there. (Hermes compares the key as it is written.)"""
    assert classify(f"{LOCAL}.terminal") == UNCLASSIFIED == classify(f"{LOCAL}.brand_new_tool")
    found = _local({"execute_code": True, tool: value})
    assert len(found) == 1 and found[0].keys[:3] == ("approvals", "ask_in_local_turns", tool), found
    assert found[0].kind == UNCLASSIFIED, found
    if tool == "terminal":
        assert _local({tool: value}, [f"{LOCAL}.terminal"]) == []             # left to the operator, as any key nobody has read


# ── the review of 4.2.6 (#787): empty values in approvals, privacy and webapp. Hermes lays a profile's file over its
# defaults key by key (hermes_cli/config.py:_deep_merge, main 77ab3783930): null at a block keeps its defaults, any
# other value that is no mapping takes the place of the whole block, an empty value at a key whose default is no block
# takes the place of that default, and approval/tool_policy.py:170-204 refuses every call for an empty rule, a rule
# whose name is blank or no text, and approvals.tools as anything but a mapping or null. Each test that closes a case
# was red at 1a082b37; the last one, like the loop over empty values above, holds what still passes. ───────────────

@pytest.mark.parametrize("unlocked", [[], ["approvals"], ["approvals.tools"], ["approvals.tools.x"]])
@pytest.mark.parametrize("rule", ["", None, [], {}], ids=repr)
def test_an_empty_approvals_tools_rule_is_refused_whatever_the_operator_allows(rule, unlocked):
    """The value-empty exemption skipped the rule of approvals.tools, so ``{"x": ""}``, null, ``[]`` and ``{}`` passed
    as if they asked or denied (the review bot and the review of 1a082b37, M1)."""
    found = findings(base(approvals={"tools": {"x": rule}}), context=CTX, unlocked=unlocked)
    assert paths(found) == [("approvals.tools.x", LOCKED)], found
    assert "only ask or deny" in found[0].text


@pytest.mark.parametrize("unlocked", [[], ["approvals"], ["approvals.tools"]])
@pytest.mark.parametrize("tools", [[], ""], ids=repr)
def test_approvals_tools_as_an_empty_list_or_text_is_refused_whatever_the_operator_allows(tools, unlocked):
    """``[]`` and ``""`` are no mapping of tool rules: Hermes puts them in place of its default ``{}`` and refuses every
    call for them (only absent, null and ``{}`` are no rules)."""
    found = findings(base(approvals={"tools": tools}), context=CTX, unlocked=unlocked)
    assert paths(found) == [("approvals.tools", LOCKED)], found
    assert "only ask or deny" in found[0].text


@pytest.mark.parametrize("unlocked", [[], ["approvals"], ["approvals.tools"]])
@pytest.mark.parametrize("key, verb", [(True, "ask"), (1, "deny"), (None, "ask"), ("", "deny"), ("  ", "ask")],
                         ids=repr)
def test_an_approvals_tools_rule_whose_name_is_blank_or_no_text_is_refused(key, verb, unlocked):
    """A tool rule's name is text that is not blank, or Hermes refuses every call for it (``_parse_rule``). The check
    turned every key into text, so ``true: ask`` passed as a rule named "True"."""
    found = findings(base(approvals={"tools": {key: verb}}), context=CTX, unlocked=unlocked)
    assert paths(found) == [(f"approvals.tools.{key}", LOCKED)], found
    assert "blank or no text" in found[0].text


def test_a_tool_rule_whose_name_is_no_text_stays_one_in_the_plain_copy():
    """The check reads the plain copy of the file (``hermes_api.to_plain``), whose keys are text: a key that is no text
    there keeps that mark, and the copy still equals its text."""
    from dsp import hermes_api

    copy = hermes_api.to_plain({"approvals": {"tools": {True: "ask", "terminal": "deny"}}})
    assert copy == {"approvals": {"tools": {"True": "ask", "terminal": "deny"}}}
    found = findings(base(approvals=copy["approvals"]), context=CTX)
    assert paths(found) == [("approvals.tools.True", LOCKED)], found


@pytest.mark.parametrize("value", [None, "", [], {}], ids=repr)
@pytest.mark.parametrize("block", ["approvals", "privacy", "webapp"])
def test_a_key_hermes_adds_to_approvals_privacy_or_webapp_is_a_finding_also_when_empty(block, value):
    """An empty value at a key no rule reads passed as absent; there it takes the place of whatever default a newer
    Hermes gives the key (the review bot on 1a082b37). The operator may still allow the key."""
    found = findings(base(**{block: {"brand_new_knob": value}}), context=CTX)
    assert paths(found) == [(f"{block}.brand_new_knob", UNCLASSIFIED)], found
    found = findings(base(**{block: {"brand_new_knob": {"deeper": value}}}), context=CTX)
    assert paths(found) == [(f"{block}.brand_new_knob.deeper", UNCLASSIFIED)], found
    for unlocked in ([f"{block}.brand_new_knob"], [block]):
        assert findings(base(**{block: {"brand_new_knob": value}}), context=CTX, unlocked=unlocked) == [], unlocked


@pytest.mark.parametrize("unlocked", [[], ["approvals", "privacy", "webapp"]])
@pytest.mark.parametrize("value", ["", [], False, 0, "off", ["x"], "  "], ids=repr)
@pytest.mark.parametrize("block", ["approvals", "privacy", "webapp"])
def test_approvals_privacy_or_webapp_as_no_block_of_settings_is_a_finding_whatever_the_operator_allows(block, value,
                                                                                                        unlocked):
    """Hermes puts any value but a block or null at one of the three in place of all of the block's defaults. ``""``
    and ``[]`` passed as empty, and an operator's entry for the block let the others through (the review bot on
    1a082b37); the README says to remove such a value."""
    found = findings(base(**{block: value}), context=CTX, unlocked=unlocked)
    assert paths(found) == [(block, LOCKED)], found
    assert "no block of settings" in found[0].text


@pytest.mark.parametrize("value", [None, {}], ids=repr)
@pytest.mark.parametrize("block", ["approvals", "privacy", "webapp"])
def test_approvals_privacy_or_webapp_as_null_or_an_empty_block_passes(block, value):
    """Null and ``{}`` at a block keep Hermes' defaults of the block (``_deep_merge`` leaves them), as absent does."""
    assert findings(base(**{block: value}), context=CTX) == []


# ── 4.2.7: the same for every block the allowlist reads key by key (#672 and the open point of #787). ``_deep_merge``
# (hermes_cli/config.py:1304-1319, main 7945d567ccb) treats every node alike, so where an empty value is no absence in
# approvals it is none in browser, voice or stt either. ───────────────────────────────────────────────────────────────

# Every node read key by key: the heads with rules below them and none of their own, the nodes between such a head and a
# rule, and the blocks with a rule that says so. A head whose keys the plugin writes (agent, gateway, memory, ...) had
# its missing value named already; the value itself was "not on the list", which an entry for the head let through.
KEY_BY_KEY = ["agent", "browser", "context", "display", "gateway", "memory", "platform_toolsets", "plugins", "providers",
              "security", "session_search", "skills", "stt", "telemetry", "terminal", "tts", "voice", "plugins.entries",
              "plugins.entries.other", "providers.corp", "security.website_blocklist", "voice.gpt_live",
              "voice.grok_live", "voice.gemini_live", "voice.elevenlabs_live", "tts.streaming", "approvals.ask_in_local_turns",
              *(f"stt.{name}" for name in sorted(allowed.STT_PROVIDERS)),
              *(f"tts.{name}" for name in sorted(allowed.TTS_PROVIDERS))]


def test_every_block_read_key_by_key_is_in_the_list_of_these_tests():
    rules = allowed.rules_for()
    heads = {r.pattern[0] for r in allowed.RULES if len(r.pattern) > 1} | {p[0] for p in allowed.REQUIRED_VALUES}
    found = {h for h in heads if rules.read_key_by_key((h,), rules.best((h,)))}
    found |= {".".join(r.pattern) for r in allowed.RULES if r.block}
    found |= {"plugins.entries", "plugins.entries.other", "providers.corp"}             # nodes between a head and a rule
    assert found == set(KEY_BY_KEY) | {"approvals", "privacy", "webapp"}, sorted(found ^ set(KEY_BY_KEY))


@pytest.mark.parametrize("unlocked", [False, True])
@pytest.mark.parametrize("value", ["", [], False, "off", ["x"]], ids=repr)
@pytest.mark.parametrize("path", KEY_BY_KEY)
def test_a_block_read_key_by_key_passes_only_as_a_block_whatever_the_operator_allows(path, value, unlocked):
    """Red on 4.2.6: ``""`` and ``[]`` passed as empty; any other value was a finding an entry for the block let
    through, and at a provider's or live engine's block (``stt.openai: off``) none at all."""
    config = _at(path, value)
    entries = [path, path.split(".")[0]] if unlocked else []
    found = [f for f in findings(config, context=CTX, unlocked=entries) if f.path == path]
    assert [f.kind for f in found] == [LOCKED] and "no block of settings" in found[0].text, found


@pytest.mark.parametrize("value", [None, {}], ids=repr)
@pytest.mark.parametrize("path", KEY_BY_KEY)
def test_a_block_read_key_by_key_as_null_or_an_empty_block_is_no_finding_itself(path, value):
    """Hermes leaves the block's defaults standing. (What the plugin writes below it is then missing: named there.)"""
    assert not [f for f in findings(_at(path, value), context=CTX) if f.path == path]


@pytest.mark.parametrize("value", [None, "", [], {}], ids=repr)
@pytest.mark.parametrize("path", [p for p in KEY_BY_KEY if p not in ("providers", "platform_toolsets",
                                                                      "plugins.entries")] + [""])
def test_a_key_no_rule_reads_is_a_finding_also_when_empty_in_every_block_and_at_the_top(path, value):
    """An empty value takes the place of whatever default a newer Hermes gives the key. Red on 4.2.6 everywhere but in
    approvals, privacy and webapp. The operator may allow the key. (Not in ``providers``, ``platform_toolsets`` and
    ``plugins.entries``: every key there is a name the operator gives, not a setting.)"""
    key = f"{path}.brand_new_knob" if path else "brand_new_knob"
    found = [f for f in findings(_at(key, value), context=CTX) if f.path == key]
    assert [(f.kind, f.unlockable) for f in found] == [(UNCLASSIFIED, True)] and "empty value" in found[0].text, found
    assert not [f for f in findings(_at(key, value), context=CTX, unlocked=[key]) if f.path == key]


# What Hermes' DEFAULT_CONFIG holds at a few deliberately unclassified keys (main 7945d567ccb).
KNOWN_DEFAULTS = {"cron": {"preflight": True, "model": ""}, "quick_commands": {}, "agent": {"environment_hint": ""},
                  "security": {"redact_secrets": True}, "gateway": {"loop_watchdog": True},
                  "display": {"runtime_footer": {"enabled": False}}, "plugins": {"auto_update_check_hours": 24}}


@pytest.mark.parametrize("path, value, absent", [
    ("cron", None, True), ("cron", {}, True), ("cron", "", False), ("cron", [], False),      # a block of defaults
    ("display.runtime_footer", None, True), ("display.runtime_footer", "", False),
    ("cron.model", "", True), ("cron.model", None, True), ("cron.preflight", "", False),       # below one
    ("quick_commands", {}, True), ("quick_commands", [], True), ("agent.environment_hint", None, True),  # empty default
    ("mcp_servers", {}, True), ("mcp_servers", None, True), ("honcho", {}, True),              # no default at all
    ("security.redact_secrets", "", False), ("security.redact_secrets", None, False),          # falsy, the default is not
    ("gateway.loop_watchdog", None, False), ("plugins.auto_update_check_hours", "", False)])
def test_an_empty_value_at_a_key_left_to_the_operator_passes_only_where_hermes_default_stays(path, value, absent):
    """The deliberately unclassified keys were read once, so an empty value there is no finding where it does nothing, by
    Hermes' own merge over its defaults: ``security.redact_secrets: ""`` is falsy where the default is true and turned
    the redaction of the profile's logs off (red on 4.2.6: every empty value passed)."""
    context = Context(workspace=WS, defaults=KNOWN_DEFAULTS)
    found = [f for f in findings(_at(path, value), context=context) if f.path == path]
    assert (found == []) is absent and all(f.kind == UNCLASSIFIED for f in found), found
    unknown = Context(workspace=WS, defaults=None)                       # Hermes cannot say its defaults
    assert [f for f in findings(_at(path, value), context=unknown) if f.path == path]


def _reviewed_defaults() -> dict:
    """The newest default of every key ``tests/contract/hermes_defaults.json`` names, as one configuration."""
    reviewed = json.loads((Path(__file__).resolve().parents[1] / "contract" / "hermes_defaults.json").read_text("utf-8"))
    out: dict = {}
    for path, values in reviewed["defaults"].items():
        node = out
        *above, last = path.split(".")
        for key in above:
            node = node.setdefault(key, {})
            if not isinstance(node, dict):
                break
        else:
            node[last] = values[-1]
    return out


def _leaves(config: dict, prefix: tuple = ()):
    for key, value in config.items():
        if isinstance(value, dict) and value:
            yield from _leaves(value, prefix + (key,))
        else:
            yield prefix + (key,), value


# The keys left to the operator where Hermes' default is a block of settings: what is in one is read key by key, and an
# empty value at a key Hermes does not know there does nothing.
KNOWN_BLOCKS = {"cron", "curator", "moa", "local_runtime", "display.runtime_footer", "gateway.bot_loop_guard",
                "gateway.respawn_storm", "gateway.restart_loop_guard", "gateway.scale_to_zero"}
# Rules that look at a value and take only certain ones, each with a text they refuse.
LOOKED_AT = {"context.engine": "lcm", "memory.provider": "mem0", "plugins.enabled": "other", "plugins.isolation": "host",
             "security.redact_phone_numbers": "off", "stt.provider": "x", "tts.provider": "x", "tts.streaming.provider": "x",
             "terminal.backend": "docker", "terminal.env_type": "docker", "display.skin": "../x"}
HOLDERS = {"empty": lambda text: {text: ""}, "null": lambda text: {text: None}, "list": lambda text: {text: []},
           "block": lambda text: {text: {}}, "deeper": lambda text: {"a": {"b": {text: ""}}}, "false": lambda text: {text: False},
           "in_a_list": lambda text: [{text: ""}], "list_below": lambda text: {text: [{}]}}


@pytest.mark.parametrize("holder", HOLDERS)
def test_a_mapping_is_no_empty_value_whatever_the_keys_in_it_hold(holder):
    """An empty value passes at a key left to the operator, and at one whose rule looks at the value. A mapping with a key in
    it is none, also where all its keys hold nothing: the text can be the key. Red on 4.2.22 and at the first commit of
    4.2.23: each value was looked at by itself, and an empty one passed at every depth."""
    context = Context(workspace=WS, defaults=_reviewed_defaults())
    passed = []
    for path in sorted({*allowed.UNCLASSIFIED_KNOWN, *LOOKED_AT} - KNOWN_BLOCKS):
        text = LOOKED_AT.get(path, "Speak warmly.")
        value = HOLDERS[holder](text)
        assert findings(_at(path, text), context=context), path
        found = [f for f in findings(_at(path, value), context=context) if f.keys[:path.count(".") + 1] == allowed.split(path)]
        if not found:
            passed.append(path)
        elif path not in LOOKED_AT:
            assert all(f.kind == UNCLASSIFIED for f in found), (path, found)
            assert findings(_at(path, value), context=context, unlocked=[path]) == [], path
    assert passed == []


def test_an_empty_value_in_a_block_of_settings_left_to_the_operator_still_passes():
    """The other side: where Hermes' default is a block, the keys in it are looked at one by one, one Hermes does not know
    included (a copy of an older or a newer Hermes); a block in it that Hermes does not know is none."""
    defaults = _reviewed_defaults()
    context = Context(workspace=WS, defaults=defaults)
    for path in sorted(KNOWN_BLOCKS):
        node = defaults
        for key in path.split("."):
            node = node[key]
        assert isinstance(node, dict) and node, path
        assert findings(_at(path, {"brand_new_knob": ""}), context=context) == [], path
        assert findings(_at(path, {"brand_new_block": {"brand_new_knob": ""}}), context=context), path


def test_a_named_preset_that_sets_nothing_passes_and_what_one_sets_is_the_operators_to_allow():
    """``moa.presets`` maps names of the operator's own to presets. A preset that sets nothing passes, as any empty value in
    that block; each key one sets is a finding, until ``member_profile_keys`` names it."""
    context = Context(workspace=WS, defaults=_reviewed_defaults())
    for name in ("default", "council"):
        for nothing in ({}, None):
            assert findings(base(moa={"presets": {name: nothing}}), context=context) == [], (name, nothing)
    config = base(moa={"presets": {"council": {"reference_models": [{"provider": "openrouter", "model": "m"}]}}})
    assert paths(findings(config, context=context)) == [("moa.presets.council.reference_models", UNCLASSIFIED)]
    assert findings(config, context=context, unlocked=["moa.presets.council"]) == []


# ── #672, point 2: the blocks of Hermes' own speech providers, key by key ──────────────────────────────────────────

ADDRESSES = ["stt.openai.base_url", "stt.xai.base_url", "stt.elevenlabs.base_url", "stt.deepinfra.base_url",
             "stt.gemini.base_url", "tts.openai.base_url", "tts.xai.base_url", "tts.xai.streaming_url",
             "tts.elevenlabs.base_url", "tts.elevenlabs.wss_url", "tts.gemini.base_url", "tts.mistral.base_url",
             "tts.minimax.base_url", "tts.deepinfra.base_url"]
HOST_FILES = ["tts.gemini.persona_prompt_file", "tts.neutts.ref_audio", "tts.neutts.ref_text", "tts.piper.voices_dir"]


@pytest.mark.parametrize("path", ADDRESSES + HOST_FILES)
def test_an_address_or_a_host_path_of_a_speech_provider_is_the_operators_to_allow(path):
    """Hermes reads each of these in its own provider's block (speech/transcription, speech/synthesis; main
    7945d567ccb): an address takes the member's audio, or the text of an answer, and the profile's key elsewhere, and a
    path is a file or folder of the host read (or filled) for a spoken answer. Red on 4.2.6: the provider's block was
    allowed whole (all but stt.gemini.base_url)."""
    found = findings(_at(path, "x"), context=CTX)
    assert paths(found) == [(path, UNCLASSIFIED)] and found[0].unlockable, found
    assert allowed.unlock_problem(path) is None and allowed.UNCLASSIFIED_KNOWN[path]
    assert findings(_at(path, "x"), context=CTX, unlocked=[path]) == []
    assert findings(_at(path, ""), context=CTX) == []                      # Hermes has no default there, or an empty one


@pytest.mark.parametrize("defaults", [{"tts": {"gemini": {"persona_prompt_file": "", "style": ""}}},
                                      {"tts": {"gemini": {"persona_prompt_file": ""}}}], ids=["with_the_key", "without_it"])
def test_the_text_on_how_geminis_voice_speaks_is_the_operators_to_allow(defaults):
    """``tts.gemini.style`` (Hermes main 822cddc67528) is left to the operator as ``persona_prompt_file`` beside it is: a
    text there is a finding that says why, and an entry of ``member_profile_keys`` opens it, but no ``${...}`` in it. An
    empty one passes, also on a Hermes without the key. Red on 4.2.22: an empty one was a finding, and none of them had a
    reason of its own."""
    path, context = "tts.gemini.style", Context(workspace=WS, defaults=defaults)
    for value in ("Speak warmly.", ["x"], {"enabled": True}, True):
        found = findings(_at(path, value), context=context)
        assert [(f.kind, f.unlockable) for f in found] == [(UNCLASSIFIED, True)], (value, found)
        assert found[0].path.startswith(path) and allowed.UNCLASSIFIED_KNOWN[path] in found[0].text, (value, found)
        assert findings(_at(path, value), context=context, unlocked=[path]) == [], value
    assert [f.kind for f in findings(_at(path, "${X}"), context=context, unlocked=[path])] == [LOCKED]
    for value in (None, "", [], {}):
        assert findings(_at(path, value), context=context) == [], value
        for held in ({"Speak warmly.": value}, {"a": {"Speak warmly.": value}}, [{"Speak warmly.": value}]):
            assert findings(_at(path, held), context=context), held
            assert findings(_at(path, held), context=context, unlocked=[path]) == [], held
    assert allowed.classify(path) == UNCLASSIFIED and allowed.is_known_unclassified(path)
    assert allowed.unlock_problem(path) is None


def test_the_speech_tables_name_every_provider_a_member_profile_may_choose():
    assert set(allowed._STT_KEYS) == allowed.STT_PROVIDERS and set(allowed._TTS_KEYS) == allowed.TTS_PROVIDERS


@pytest.mark.parametrize("config", [
    {"stt": {"enabled": True, "provider": "local", "local": {"model": "small", "language": "de", "device": "cpu",
                                                             "compute_type": "int8", "vad": False}}},
    {"stt": {"openai": {"model": "whisper-1", "language": "", "timeout": 60, "max_retries": 1, "api_key": "k",
                        "streaming_model": "gpt-live-transcribe"}}},
    {"stt": {"xai": {"model": "", "language": "de", "format": True, "diarize": True},
             "elevenlabs": {"model_id": "scribe_v2", "language_code": "deu", "tag_audio_events": False}}},
    {"tts": {"provider": "openai", "openai": {"voice": "marin", "instructions": "Speak warmly.", "speed": 1.1,
                                              "consent_attestation": "", "pcm_sample_rate": 24000}}},
    {"tts": {"gemini": {"model": "m", "voice": "Kore", "audio_tags": {"enabled": True}},
             "minimax": {"region": "global", "group_id": "1", "emotion": "neutral", "max_text_length": 500}}},
    {"tts": {"piper": {"voice": "/srv/voices/own.onnx", "length_scale": 1.2}, "neutts": {"model": "m", "device": "cpu"},
             "streaming": {"min_len": 6, "provider": "auto"}, "keep_warm_seconds": 0}},
])
def test_what_chooses_model_voice_language_and_quality_stays_allowed(config):
    assert findings(base(**config), context=CTX) == []


@pytest.mark.parametrize("name, passes", [("auto", True), ("elevenlabs", True), ("", True), (None, True),
                                          ("someones_streamer", False)])
def test_a_pinned_streamer_is_one_of_hermes_own_as_the_provider_is(name, passes):
    """``tts.streaming.provider`` pins a streamer by name, a plugin's provider among them
    (speech/synthesis/streaming.py:resolve_streaming_provider): held to Hermes' own names like ``tts.provider``. Red on
    4.2.6: the block tts.streaming was allowed whole."""
    found = findings(base(tts={"streaming": {"provider": name}}), context=CTX, unlocked=["tts.streaming.provider"])
    assert paths(found) == ([] if passes else [("tts.streaming.provider", LOCKED)]), found


# ── a key with a dot in its name (the review bot on PR #787) ───────────────────────────────────────────────────────

def test_a_key_that_holds_a_dot_has_a_path_of_its_own_and_is_not_offered_as_the_nested_one():
    """``approvals: {"a.b": 1}`` and ``approvals: {a: {b: 1}}`` had one finding path, so the settings page offered the
    nested one for the literal key, and the entry opened nothing. The literal key now reads ``approvals."a.b"``, no
    entry can name it, and the finding says so. Red on 4.2.6: the same path twice, both offered."""
    literal = findings(base(approvals={"a.b": 1}), context=CTX)
    nested = findings(base(approvals={"a": {"b": 1}}), context=CTX)
    assert paths(literal) == [('approvals."a.b"', UNCLASSIFIED)] and paths(nested) == [("approvals.a.b", UNCLASSIFIED)]
    assert nested[0].unlockable and not literal[0].unlockable
    assert "no entry of member_profile_keys names it" in literal[0].text and "no entry" not in nested[0].text
    assert findings(base(approvals={"a": {"b": 1}}), context=CTX, unlocked=["approvals.a.b"]) == []
    assert findings(base(approvals={"a.b": 1}), context=CTX, unlocked=["approvals.a.b", 'approvals."a.b"']) == literal
    both = findings(base(approvals={"a.b": 1, "a": {"b": 1}}), context=CTX)
    assert len({f.path for f in both}) == 2, both


def test_a_reference_hides_no_finding_of_another_key_whose_path_reads_alike():
    """A key that holds a quotation mark can get the text of one that holds a dot (the review of #793): ``'"a'`` with
    ``'b"'`` in it and ``a.b`` are both ``approvals."a.b"``. The rule that a ``${...}`` reference's locked finding stands
    for the unclassified one of the same key compared that text, and the other key's finding was not shown until the
    reference was gone. Red on 4.2.8: one finding."""
    config = base(approvals={"a.b": 1, '"a': {'b"': "${X}"}})
    found = [f for f in findings(config, context=CTX) if f.path == 'approvals."a.b"']
    assert sorted((f.kind, f.keys) for f in found) == [(LOCKED, ("approvals", '"a', 'b"')),
                                                       (UNCLASSIFIED, ("approvals", "a.b"))], found


def test_every_finding_of_a_configuration_carries_its_keys():
    """What compares findings compares their keys: each finding has them, also one for a value the plugin writes that is
    missing or another, and their text is the finding's path."""
    config = base(terminal={"cwd": "/elsewhere"}, cron={"x": 1}, hooks={"a": "b"}, approvals={"a.b": "${X}"},
                  agent={"disabled_toolsets": "text"}, stt="", gateway={"x": {"y": 1}})
    config["memory"].pop("memory_enabled")
    found = findings(config, context=Context(workspace=WS, toolsets_off=frozenset({"terminal"})))
    assert {f.kind for f in found} == {LOCKED, REQUIRED, UNCLASSIFIED} and len(found) >= 8, found
    assert [f for f in found if not f.keys or allowed.dotted(f.keys) != f.path] == []


@pytest.mark.parametrize("key", ["", "*", " x", "x "], ids=repr)
def test_no_entry_can_name_a_blank_starred_or_padded_key_either(key):
    found = findings(base(approvals={key: 1}), context=CTX)
    assert [(f.kind, f.unlockable) for f in found] == [(UNCLASSIFIED, False)], found


def test_a_key_that_reads_as_a_variable_of_the_env_is_not_offered_either():
    """``env:FOO`` at the top of config.yaml: the entry of that name allows the .env variable, not the key."""
    found = findings(base(**{"env:FOO": 1}), context=CTX)
    assert [(f.kind, f.unlockable) for f in found] == [(UNCLASSIFIED, False)], found
    assert findings(base(**{"env:FOO": 1}), context=CTX, unlocked=["env:FOO"]) == found


def test_a_finding_at_a_key_left_to_the_operator_says_why_and_that_it_may_be_allowed():
    found = findings(_at("stt.openai.base_url", "http://127.0.0.1:9000/v1"), context=CTX)
    assert "the audio members send" in found[0].text and "you may allow it" in found[0].text
    dotted_ = findings(base(cron={"a.b": "x"}), context=CTX)
    assert "you may allow it" not in dotted_[0].text and "no entry" in dotted_[0].text, dotted_


def test_a_dotted_key_does_not_pass_for_a_deliberately_unclassified_nested_one():
    """``stt: {"openai.base_url": ...}`` is no key Hermes reads; its text path equalled the nested key's."""
    assert allowed._known(("stt", "openai.base_url")) is None and allowed._known(("stt", "openai", "base_url"))


# ── auth.inherit_default_logins, and the other keys of that Hermes (4.2.29) ──────────────────────────

LOGINS = "auth.inherit_default_logins"
HAS_LOGINS = [{"auth": {"inherit_default_logins": True}}, {"auth": {"inherit_default_logins": False}}]
HAS_THEM_NOT = [{}, {"auth": {}}, {"auth": None}, {"auth": {"adopt_external_logins": True}}, *HAS_IT]
BY_HAND = f"; an apply writes it, and so does `hermes -p <profile> config set {LOGINS} false`"
SAYS = "a member profile has to carry this value; the check does not say whether the profile has a login, or whose"


def _inherits(section, defaults, unlocked=()):
    config = {**base(hermes={}), "session_search": {"allow_cross_profile": False}, **({} if section is None else {"auth": section})}
    return findings(config, context=Context(workspace=WS, defaults=defaults), unlocked=unlocked)


@pytest.mark.parametrize("unlocked", [[], ["auth"], [LOGINS], ["auth", LOGINS, "curator"]], ids=len)
@pytest.mark.parametrize("defaults", [*HAS_LOGINS, None], ids=["on", "off", "cannot say"])
def test_where_hermes_has_the_setting_only_false_passes_and_the_finding_says_what_to_set(defaults, unlocked):
    """Exactly ``false``, whatever Hermes' own default is and whatever the operator allows. The finding says what the value does and
    who writes it, word for word, and nothing of a login the profile has or lacks. Red on 4.2.28: every value passed, and none."""
    assert _inherits({"inherit_default_logins": False}, defaults, unlocked) == []
    assert _inherits({"inherit_default_logins": False, "codex_login_flow": "browser"}, defaults, unlocked) == []
    for missing in (None, {}, {"adopt_external_logins": False}):
        (found,) = _inherits(missing, defaults, unlocked)
        assert (found.path, found.kind, found.unlockable) == (LOGINS, REQUIRED, False), (missing, found)
        assert found.text == f"{LOGINS} is not set (the plugin sets it to False): {SAYS}{BY_HAND}"
    for value in (True, "true", "false", "off", "no", 0, 1, 0.0, None, "", [], {}, [False], {"enabled": False}, "${X}"):
        (found,) = _inherits({"inherit_default_logins": value}, defaults, unlocked)
        assert (found.path, found.kind, found.unlockable) == (LOGINS, REQUIRED, False), (value, found)
        assert found.text.endswith(f", not False: {SAYS}{BY_HAND}"), (value, found)
    found = _inherits({"inherit_default_logins": False, "something_new": 1}, defaults)          # a key nobody has read
    assert [(f.path, f.kind, f.unlockable) for f in found] == [("auth.something_new", UNCLASSIFIED, True)], found
    assert _inherits({"inherit_default_logins": False, "something_new": 1}, defaults, ["auth.something_new"]) == []
    for section in (False, "", "a text", ["a"]):                     # none is a block of settings: an apply does not write into it
        (found,) = _inherits(section, defaults, unlocked)
        assert (found.path, found.kind) == (LOGINS, REQUIRED) and "(not while auth is no block of settings" in found.text, found
    assert "set by the plugin" in allowed.unlock_problem(LOGINS)


@pytest.mark.parametrize("defaults", HAS_THEM_NOT, ids=repr)
def test_where_hermes_does_not_have_it_every_line_of_auth_passes_that_passed(defaults):
    """What passed under 4.2.28 on such a Hermes passes: nothing is asked for, and the value may be any. A ``${...}`` stays refused."""
    for section in (None, {}, False, "", "a text", {"adopt_external_logins": True}, {"codex_login_flow": "browser"}, {"something_new": 1},
                    *({"inherit_default_logins": value} for value in (True, False, "false", 0, None, "", [], {}, {"enabled": True}))):
        assert _inherits(section, defaults) == [], section
    assert paths(_inherits({"inherit_default_logins": "${X}"}, defaults)) == [(LOGINS, LOCKED)]


@pytest.mark.parametrize("defaults", [{"browser": {"chromium_sandbox": "auto"}}, {"browser": {"cdp_url": ""}}, {}, None], ids=repr)
def test_whether_the_browser_may_start_without_its_sandbox_is_the_operators_to_allow(defaults):
    """``browser.chromium_sandbox``: every value is a finding, as under 4.2.28, an empty one too, also on a Hermes without the key,
    and an entry opens it, as under 4.2.28. New is the reason in the text."""
    path, context = "browser.chromium_sandbox", Context(workspace=WS, defaults=defaults)
    for value in ("auto", "required", "x", False, 0, None, "", [], {}, {"a": ""}, {"a": {"b": None}}, ["x"]):
        found = findings(_at(path, value), context=context)
        assert [(f.kind, f.unlockable) for f in found] == [(UNCLASSIFIED, True)] and "without its sandbox" in found[0].text, (value, found)
        for entry in (path, "browser"):
            assert findings(_at(path, value), context=context, unlocked=[entry]) == [], (value, entry)
    assert [f.kind for f in findings(_at(path, "${X}"), context=context, unlocked=[path])] == [LOCKED]
    assert allowed.unlock_problem(path) is None
    assert allowed.SET_WHEN_EMPTY <= {allowed.split(key) for key in allowed.UNCLASSIFIED_KNOWN}


def test_every_mention_in_a_message_past_the_bots_connection_is_nobodys_to_open_for_a_member_profile():
    key = "discord.allow_all_mentions_in_direct_sends"
    for value in (False, None, "", [], {}):
        assert findings(_at(key, value), context=CTX) == [], value
    for value in (True, "true", "false", 1, 0, {"enabled": False}):
        (found,) = findings(_at(key, value), context=CTX, unlocked=["discord", key])
        assert (found.path, found.kind) == (key, LOCKED), (value, found)
    assert "is locked" in allowed.unlock_problem(key)
