"""Repository hygiene: manifest/version consistency, license, and the private-value scan."""

from __future__ import annotations

import ast
import importlib.util
import os
import re
import subprocess
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[2]


def _load_yaml(text: str):
    try:
        import yaml  # PyYAML

        return yaml.safe_load(text)
    except ImportError:
        from ruamel.yaml import YAML

        return YAML(typ="safe").load(text)


def _module_constant(path: Path, name: str):
    tree = ast.parse(path.read_text(encoding="utf-8"))
    for node in tree.body:
        if isinstance(node, ast.Assign) and any(isinstance(t, ast.Name) and t.id == name for t in node.targets):
            return ast.literal_eval(node.value)
    raise AssertionError(f"{name} not found in {path}")


def test_manifest_fields():
    manifest = _load_yaml((ROOT / "plugin.yaml").read_text(encoding="utf-8"))
    assert manifest["manifest_version"] == 2
    assert manifest["name"] == "ctx_discord_policy"
    assert manifest["license"] == "MPL-2.0"
    assert manifest["author"] == "Jan-Stefan Janetzky"
    assert manifest["requires_hermes"].startswith(">=")
    assert set(manifest["provides_hooks"]) == {"pre_llm_call", "pre_tool_call", "transform_llm_output",
                                               "pre_gateway_dispatch", "pre_api_request", "post_api_request", "on_stream_end"}
    assert manifest["provides_middleware"] == ["llm_request"]
    assert manifest["provides_tools"] == ["policy_channel_history"]
    schema = manifest["config_schema"]
    # #268: Hermes' form edits a ``list`` field as JSON; without a type the list setting is a text field
    # (Hermes' default type) and Hermes does not type-check the stored value, so YAML lists stay valid.
    assert "type" not in schema["operators"] and schema["operators"]["default"] == ""
    assert "locked_profiles" not in schema and "bot_messages" not in schema
    assert "123456789012345678, 234567890123456789" in schema["operators"]["description"]
    assert "Operators page" in schema["frame_prompt"]["description"]      # where the multi-line editor is


def test_versions_agree():
    manifest = _load_yaml((ROOT / "plugin.yaml").read_text(encoding="utf-8"))
    shim = _module_constant(ROOT / "__init__.py", "PLUGIN_VERSION")
    package = _module_constant(ROOT / "dsp" / "__init__.py", "__version__")
    assert str(manifest["version"]) == shim == package


def test_license_is_mpl_2_0():
    text = (ROOT / "LICENSE").read_text(encoding="utf-8")
    assert text.startswith("Mozilla Public License Version 2.0\n")
    assert "Exhibit A - Source Code Form License Notice" in text


# Directories a test run or a local checkout leaves next to the tracked files (used without git only).
_UNTRACKED_DIRS = {"node_modules", "__pycache__", ".pytest_cache", "contract-out"}


def _tree_files() -> list[str]:
    """The plugin's files: what git tracks here (the private-value scan's list), or (no checkout) every file
    outside the untracked dirs."""
    scan = _scanner()
    try:
        names = scan.tracked_files(ROOT)
    except scan.ScanError:
        names = []
    return names or [p.relative_to(ROOT).as_posix() for p in ROOT.rglob("*")
                     if p.is_file() and not _UNTRACKED_DIRS & set(p.relative_to(ROOT).parts)]


def _hidden(char: str) -> bool:
    """Format characters (zero-width, joiners, byte order mark, bidirectional controls, tag characters) and
    control characters other than tab, line feed and carriage return: none of them shows in an editor or a
    diff."""
    import unicodedata

    category = unicodedata.category(char)
    return category == "Cf" or (category == "Cc" and char not in "\t\n\r")


def test_no_invisible_characters_in_the_tree():
    """Every such character is written as an escape sequence. Hermes' install scanner rates a literal one as
    text hiding (high), which turns ``hermes plugins install`` into a confirmation prompt, refused without a
    terminal; and nobody reviewing the file can see it."""
    import unicodedata

    found = []
    for name in _tree_files():
        path = ROOT / name
        if path.is_symlink() or not path.is_file():
            continue
        try:
            text = path.read_bytes().decode("utf-8")
        except UnicodeDecodeError:
            continue  # binary (the banner, images): not source
        for number, line in enumerate(text.split("\n"), 1):
            for char in sorted({c for c in line if _hidden(c)}):
                found.append(f"{name}:{number}: U+{ord(char):04X} {unicodedata.name(char, '')}")
    assert not found, "write these as escape sequences:\n" + "\n".join(found)


def _readme_section(title: str) -> str:
    text = (ROOT / "README.md").read_text(encoding="utf-8")
    match = re.search(rf"^## {re.escape(title)}\n(.*?)(?=^## |\Z)", text, re.M | re.S)
    assert match, f"README has no section {title!r}"
    return match.group(1)


def test_install_is_named_for_every_profile():
    """A Hermes profile finds plugins only in its own home (tests/contract/test_install.py), so enabling the
    plugin in a profile it was never installed in fails ("No plugin named ..."): the README installs it there."""
    section = _readme_section("Install")
    main = re.search(r"^hermes plugins install (\S+) --enable$", section, re.M)
    assert main, "the install command"
    assert f"\nhermes -p <profile> plugins install {main.group(1)} --enable\n" in section
    assert "plugins enable ctx_discord_policy" not in section


def test_readme_says_what_host_isolation_leaves():
    """Under host isolation Hermes skips plugin commands (tests/contract/test_status_contract.py): no status
    can say anything there, so the README names the command's absence and Hermes' own view instead."""
    section = " ".join(_readme_section("Before you start").split())
    assert "says so in the status" not in section
    assert "there is no `hermes ctx-discord-policy` command" in section
    assert "`hermes plugins info ctx_discord_policy`" in section
    # The settings page backend is mounted in the plugin host (hermes_cli/web_server_dashboard.py) and says so.
    assert "the settings page still opens" in section and "not active" in section
    assert "does not run at all" not in " ".join((ROOT / "README.md").read_text(encoding="utf-8").split())


def _runtime_sources() -> str:
    return "\n".join(p.read_text(encoding="utf-8") for p in sorted((ROOT / "dsp").rglob("*.py")))


def test_readme_names_every_public_registration_and_no_change_to_hermes():
    """What the plugin registers (from the code) is named; the code assigns nothing to Hermes and touches no
    sys.modules (the admission lint runs in tests/contract/test_lint.py as well). What it does in a second Hermes is named: two
    functions of Hermes' that one file there takes the place of, and no other does."""
    sys.path.insert(0, str(ROOT))
    try:
        from dsp.instance import Instance
        from dsp.policy.hooks import hook_names
    finally:
        sys.path.remove(str(ROOT))
    member = Instance(plugin_id="ctx_discord_policy", profile="members", home=ROOT, root=ROOT)
    manifest = _load_yaml((ROOT / "plugin.yaml").read_text(encoding="utf-8"))
    section = " ".join(_readme_section("Safety in short").split())
    for name in {*hook_names(member), *manifest["provides_hooks"], *manifest["provides_middleware"]}:
        assert f"`{name}`" in section, name
    assert "`policy_channel_history`" in section and "No Hermes code is changed" in section
    assert "sys.modules" not in _runtime_sources()      # Hermes' own core-override lint: tests/contract/test_lint.py
    from dsp.second import smaller

    assert f"`{smaller.METHOD}`" in section and f"`{'.'.join(smaller.AS_PNG)}`" in section
    assert [path.name for path in sorted((ROOT / "dsp").rglob("*.py")) if "setattr(cls, METHOD" in path.read_text(encoding="utf-8")] == ["smaller.py"]


def test_readme_names_the_reads_outside_the_published_api():
    """Each read of a Hermes module outside its published plugin API is named in the disclosure, and the code
    has no other: a new one fails here until the README names it."""
    section = " ".join(_readme_section("Safety in short").split())
    sources = _runtime_sources()
    private = {"from gateway import profile_routing": "`gateway.profile_routing`",
               "from hermes_cli.config_effective import load_user_config_effective":
                   "`hermes_cli.config_effective.load_user_config_effective`",
               "from hermes_cli.tools_config import _get_platform_tools": "`hermes_cli.tools_config._get_platform_tools`",
               "from hermes_cli.config_effective import _effective": "`hermes_cli.config_effective._effective`",
               "from hermes_cli.managed_scope import load_managed_env": "`hermes_cli.managed_scope.load_managed_env`",
               "from hermes_cli.env_loader import _parse_dotenv_file": "`hermes_cli.env_loader._parse_dotenv_file`",
               "from hermes_cli.tools_config import _get_plugin_toolset_keys":
                   "`hermes_cli.tools_config._get_plugin_toolset_keys`",
               "from toolsets import TOOLSETS": "`toolsets.TOOLSETS`",
               "from speech.transcription.settings import BUILTIN_STT_PROVIDERS":
                   "`speech.transcription.settings.BUILTIN_STT_PROVIDERS`",
               "from speech.command_provider import BUILTIN_TTS_PROVIDERS":
                   "`speech.command_provider.BUILTIN_TTS_PROVIDERS`",
               "from tools.transcription_common import BUILTIN_STT_PROVIDERS":
                   "`tools.transcription_common.BUILTIN_STT_PROVIDERS`",
               "from tools.tts_tool import BUILTIN_TTS_PROVIDERS": "`tools.tts_tool.BUILTIN_TTS_PROVIDERS`",
               "from hermes_cli.config_backups import backup_config, list_config_backups":
                   "`hermes_cli.config_backups.backup_config`",
               "from hermes_cli.left_core_migration import LEFT_CORE": "`hermes_cli.left_core_migration.LEFT_CORE`",
               "from hermes_cli.left_core_migration import feature_in_use":
                   "`hermes_cli.left_core_migration.feature_in_use`",
               "from hermes_cli.left_core_migration import migrate": "`hermes_cli.left_core_migration.migrate`",
               "from gateway.run import _profile_runtime_scope, load_gateway_config_for_runner":
                   "`gateway.run.load_gateway_config_for_runner`",
               "from plugins.platforms.discord.adapter import DiscordAdapter":
                   "`plugins.platforms.discord.adapter.DiscordAdapter`",
               "from tui_gateway.launch_profile_policy import owner_secret_scope":
                   "`tui_gateway.launch_profile_policy.owner_secret_scope`",
               "from tui_gateway.launch_profile_policy import capture_launch_env":
                   "`tui_gateway.launch_profile_policy.capture_launch_env`",
               "from hermes_cli.env_loader import get_secret_source_values, has_nonblank_dotenv_value":
                   "`hermes_cli.env_loader.has_nonblank_dotenv_value`",
               "from gateway.config_loader import bridged_allow_all_users":
                   "`gateway.config_loader.bridged_allow_all_users`",
               "from hermes_cli.managed_scope import get_managed_dir": "`hermes_cli.managed_scope.get_managed_dir`",
               "from hermes_cli.managed_scope import _DEFAULT_MANAGED_DIR": "`hermes_cli.managed_scope._DEFAULT_MANAGED_DIR`",
               "from gateway.run_sessions_only import": "`gateway.run_sessions_only.running_gateway_is_sessions_only`",
               "from agent.agent_runtime_helpers import strip_think_blocks": "`agent.agent_runtime_helpers.strip_think_blocks`",
               "from hermes_cli.fallback_config import get_fallback_chain":
                   "`hermes_cli.fallback_config.get_fallback_chain`",
               "from hermes_cli.runtime_provider_custom import named_custom_provider_config_path":
                   "`hermes_cli.runtime_provider_custom.named_custom_provider_config_path`"}
    for statement, named in private.items():
        assert statement in sources, statement
        assert named in section, named
    assert "`hermes_cli.config_backups.list_config_backups`" in section
    # the count the README gives is the number of names (the install contract test pins the same ones)
    assert "Thirty-four names outside Hermes' published plugin API" in section


def test_readme_names_every_environment_key_the_plugin_reads():
    section = " ".join(_readme_section("Safety in short").split())
    sys.path.insert(0, str(ROOT))
    try:
        from dsp.managed.apply import ENV_KEYS
    finally:
        sys.path.remove(str(ROOT))
    for key in ENV_KEYS:
        assert f"`{key}`" in section, key


def test_readme_names_every_key_the_plugin_writes():
    sys.path.insert(0, str(ROOT))
    try:
        from dsp.capabilities import Capabilities
        from dsp.managed.desired import Desired, Server, default_wish, member_wish, owner_wish
    finally:
        sys.path.remove(str(ROOT))
    desired = Desired(operators=("1" * 18,), general_profile="members", caps=Capabilities(),
                      servers=(Server("2" * 18, "active", "members", member_roles=("3" * 18,)),))
    keys = set(default_wish(desired, {"2" * 18}).lists) | set(default_wish(desired, {"2" * 18}).scalars)
    member = member_wish("members", "/srv/hermes/profiles/members", ["a-skill"], defaults=None)      # every key it can write
    keys |= set(member.scalars) | set(member.lists) | set(owner_wish("owner").scalars) | {"profile_routes"}
    section = _readme_section("What the plugin writes into Hermes' configuration")
    for key in keys:
        assert f"`{key}" in section, key


def test_readme_discloses_cost_memory_and_member_text():
    section = " ".join(_readme_section("Safety in short").split())
    assert "Members' turns run on your account" in section and "at your cost" in section and "no rate limit of its own" in section
    assert "member profile's memory" in section and "external memory provider is refused" in section
    assert "the message you reply to" in section and "linked messages" in section
    assert "not a tenant boundary" in section


def test_no_text_says_that_a_member_profile_has_a_login_or_answers_with_one_of_its_own():
    """The check asks for ``auth.inherit_default_logins: false`` and says nothing of the logins of the profile. The README and the
    changelog each say so once, in the sentence that names the value."""
    readme = " ".join((ROOT / "README.md").read_text(encoding="utf-8").split())
    changes = " ".join((ROOT / "CHANGELOG.md").read_text(encoding="utf-8").split("## 4.2.28\n")[0].split())
    for text in (readme, changes):
        assert text.count("`check-profile` asks for this value and nothing more: it does not say whether the profile has a login, "
                          "or whose it is") == 1
        for promise in ("login of its own", "logins of its own", "its own login", "own logins", "profile's own login", "provider and bill",
                        "signs in with"):
            assert promise not in text, promise


def test_readme_says_each_member_has_an_own_session_until_hermes_shares_one():
    text = " ".join((ROOT / "README.md").read_text(encoding="utf-8").split())
    assert "runs each member of a conversation channel in their own session" in text
    assert "`discord.shared_session_channels`" in text


def _update_order(text: str) -> tuple[int, int, int, int, str]:
    """In ``text`` (whitespace folded, lower case): where it first names ``check-profile``, where it says to fix
    (from shortly before that on), where it says to go on until the profile passes, where it first restarts the
    gateway after it, and what follows the restart."""
    low = " ".join(text.split()).lower()
    check = low.find("check-profile")
    fix = low.find("fix", max(0, check - 40)) if check >= 0 else -1
    passes = re.search(r"until (?:it|the profile) passes", low[check:]) if check >= 0 else None
    restart = low.find("restart the gateway", check) if check >= 0 else -1
    return (check, fix, check + passes.start() if passes else -1, restart,
            low[restart:restart + 200] if restart >= 0 else "")


def test_the_update_order_has_member_profiles_pass_their_check_before_the_restart():
    """The review bot on PR #714 at 280af5c4: the gateway's start acts on some of what a finding names (Hermes installs
    a feature that left its core, such as Spotify for ``platform_toolsets.discord: [spotify]``, into a member profile
    that uses it, before an apply can refuse the profile). Every text that gives the order after an update says to
    check each member profile, fix what it finds and check again, before the restart; the apply after the restart
    stays. Red before: the README checked and restarted, the changelog, the apply's note and the gateway's log line
    restarted first."""
    from dsp.managed import apply as apply_mod

    changelog = (ROOT / "CHANGELOG.md").read_text(encoding="utf-8")
    texts = {
        "README Install": _readme_section("Install"),
        "README Upgrading from 4.2.14": _readme_section("Upgrading from 4.2.14"),
        "README Upgrading from 4.2.13": _readme_section("Upgrading from 4.2.13"),
        "README Upgrading from 4.2.12": _readme_section("Upgrading from 4.2.12"),
        "README Upgrading from 4.2.10": _readme_section("Upgrading from 4.2.10"),
        "README Upgrading from 4.2.9": _readme_section("Upgrading from 4.2.9"),
        "README Upgrading from 4.2.8": _readme_section("Upgrading from 4.2.8"),
        "README Upgrading from 4.2.6": _readme_section("Upgrading from 4.2.6"),
        "README Upgrading from 4.2.5": _readme_section("Upgrading from 4.2.5"),
        "README Upgrading from 4.2.4": _readme_section("Upgrading from 4.2.4"),
        "README Upgrading from 4.2.3": _readme_section("Upgrading from 4.2.3"),
        "CHANGELOG 4.2.30": changelog[changelog.index("## 4.2.30"):changelog.index("\n## ", changelog.index("## 4.2.30"))],
        "CHANGELOG 4.2.29": changelog[changelog.index("## 4.2.29"):changelog.index("\n## ", changelog.index("## 4.2.29"))],
        "CHANGELOG 4.2.28": changelog[changelog.index("## 4.2.28"):changelog.index("\n## ", changelog.index("## 4.2.28"))],
        "CHANGELOG 4.2.27": changelog[changelog.index("## 4.2.27"):changelog.index("\n## ", changelog.index("## 4.2.27"))],
        "CHANGELOG 4.2.26": changelog[changelog.index("## 4.2.26"):changelog.index("\n## ", changelog.index("## 4.2.26"))],
        "CHANGELOG 4.2.25": changelog[changelog.index("## 4.2.25"):changelog.index("\n## ", changelog.index("## 4.2.25"))],
        "CHANGELOG 4.2.24": changelog[changelog.index("## 4.2.24"):changelog.index("\n## ", changelog.index("## 4.2.24"))],
        "CHANGELOG 4.2.23": changelog[changelog.index("## 4.2.23"):changelog.index("\n## ", changelog.index("## 4.2.23"))],
        "CHANGELOG 4.2.20": changelog[changelog.index("## 4.2.20"):changelog.index("\n## ", changelog.index("## 4.2.20"))],
        "CHANGELOG 4.2.19": changelog[changelog.index("## 4.2.19"):changelog.index("\n## ", changelog.index("## 4.2.19"))],
        "CHANGELOG 4.2.18": changelog[changelog.index("## 4.2.18"):changelog.index("\n## ", changelog.index("## 4.2.18"))],
        "CHANGELOG 4.2.17": changelog[changelog.index("## 4.2.17"):changelog.index("\n## ", changelog.index("## 4.2.17"))],
        "CHANGELOG 4.2.16": changelog[changelog.index("## 4.2.16"):changelog.index("\n## ", changelog.index("## 4.2.16"))],
        "CHANGELOG 4.2.15": changelog[changelog.index("## 4.2.15"):changelog.index("\n## ", changelog.index("## 4.2.15"))],
        "CHANGELOG 4.2.14": changelog[changelog.index("## 4.2.14"):changelog.index("\n## ", changelog.index("## 4.2.14"))],
        "CHANGELOG 4.2.13": changelog[changelog.index("## 4.2.13"):changelog.index("\n## ", changelog.index("## 4.2.13"))],
        "CHANGELOG 4.2.12": changelog[changelog.index("## 4.2.12"):changelog.index("\n## ", changelog.index("## 4.2.12"))],
        "CHANGELOG 4.2.11": changelog[changelog.index("## 4.2.11"):changelog.index("\n## ", changelog.index("## 4.2.11"))],
        "CHANGELOG 4.2.10": changelog[changelog.index("## 4.2.10"):changelog.index("\n## ", changelog.index("## 4.2.10"))],
        "CHANGELOG 4.2.9": changelog[changelog.index("## 4.2.9"):changelog.index("\n## ", changelog.index("## 4.2.9"))],
        "CHANGELOG 4.2.8": changelog[changelog.index("## 4.2.8"):changelog.index("\n## ", changelog.index("## 4.2.8"))],
        "CHANGELOG 4.2.7": changelog[changelog.index("## 4.2.7"):changelog.index("\n## ", changelog.index("## 4.2.7"))],
        "CHANGELOG 4.2.6": changelog[changelog.index("## 4.2.6"):changelog.index("\n## ", changelog.index("## 4.2.6"))],
        "CHANGELOG 4.2.5": changelog[changelog.index("## 4.2.5"):changelog.index("\n## ", changelog.index("## 4.2.5"))],
        "CHANGELOG 4.2.4": changelog[changelog.index("## 4.2.4"):changelog.index("\n## ", changelog.index("## 4.2.4"))],
        "the apply's note": apply_mod.version_note("4.2.4", "4.2.5"),
        "the gateway's log line": (ROOT / "dsp" / "managed" / "withdraw.py").read_text(encoding="utf-8"),
    }
    for name, text in texts.items():
        check, fix, passes, restart, after = _update_order(text)
        assert 0 <= check < restart and 0 <= fix < restart, (name, check, fix, restart)
        assert check < passes < restart, (name, passes, restart)      # again after the fix: a finding can hide another
        assert "then apply" in after, (name, after)                   # the apply after the restart stays


def test_readme_links_nothing_above_the_plugin_directory():
    """An installed copy is the plugin directory alone: a relative path out of it (the banner) leads nowhere
    there, and Hermes' install scanner reports it as a path traversal."""
    text = (ROOT / "README.md").read_text(encoding="utf-8")
    assert not re.findall(r"""(?:\]\(|src=["']|href=["'])\.\./""", text)


def _scanner():
    name = "dsp_private_scan"
    spec = importlib.util.spec_from_file_location(name, ROOT / "ci" / "private_scan.py")
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


KEY = b"synthetic-test-key-0123456789abcdef"
# Assembled at run time: the scanner's generic rule flags any literal UUID in the tree.
SYNTHETIC_UUID_PARTS = ("0123abcd", "4567", "89ab", "cdef", "0123456789ab")


def _patterns(scan, tmp_path, *entries, canary=True):
    lines = [scan.pattern_line(KEY, "key-check", "-")] if canary else []
    lines += [scan.pattern_line(KEY, kind, value) for kind, value in entries]
    path = tmp_path / "patterns.txt"
    path.write_text("\n".join(lines) + "\n", encoding="utf-8")
    return scan.load_patterns(path, key=KEY)


def test_pattern_file_is_keyed_and_complete():
    scan = _scanner()
    text = (ROOT / "ci" / "private_patterns.txt").read_text(encoding="utf-8")
    patterns = scan.load_patterns()  # validates every line
    assert patterns.count >= 23, "private patterns were removed (DESIGN 11.3 list)"
    assert sum(1 for line in text.splitlines() if line.startswith("key-check ")) == 1
    for line in text.splitlines():
        if line and not line.startswith("#"):
            assert scan.LINE_RE.match(line), line
    assert not re.search(r"(?<![0-9a-f])\d{15,21}(?![0-9a-f])", text), "plain snowflake in pattern file"


def test_wrong_key_is_refused(tmp_path):
    scan = _scanner()
    path = tmp_path / "patterns.txt"
    path.write_text(scan.pattern_line(KEY, "key-check", "-") + "\n", encoding="utf-8")
    with pytest.raises(scan.ScanError):
        scan.load_patterns(path, key=b"another-key-that-is-long-enough-000")
    path.write_text(scan.pattern_line(KEY, "word", "zebraquokka") + "\n", encoding="utf-8")
    with pytest.raises(scan.ScanError):  # no key-check line at all
        scan.load_patterns(path, key=KEY)


def test_scanner_finds_disguised_values(tmp_path):
    scan = _scanner()
    pats = _patterns(scan, tmp_path, ("word", "zebraquokka"), ("word", "zq"),
                     ("snowflake", "987654321098765432"), ("path", "/opt/zz-private"), ("date", "1999-12-31"),
                     ("uuid", "-".join(SYNTHETIC_UUID_PARTS)))
    hits = [
        "ZebraQuokkaBot", "myzebraquokka2", "zebra-quokka", "hermes_zebraquokka_x", "ＺｅｂｒａＱｕｏｋｋａ",
        "zq here", "ZqBot", "zq2", "id = 987_654_321_098_765_432", "x987654321098765432y",
        "987.654.321.098.765.432", "/opt//zz-private/sub", "on 1999-12-31", "31.12.1999", "19991231",
        "".join(SYNTHETIC_UUID_PARTS),
    ]
    for text in hits:
        assert scan.scan_text("t", text, KEY, pats, generic=False), text
    for text in ("zebra quokka", "zqx", "98765432109876543", "/opt/zz-public", "1999-12-30", "1.2.3"):
        assert not scan.scan_text("t", text, KEY, pats, generic=False), text


def test_a_text_read_before_costs_nothing_again_and_is_reported_again(tmp_path, monkeypatch):
    """The history holds every version of every file, and a version repeats nearly all of the one before it. A keyed
    digest for each substring of each version took the scan to 216 s of its job's 300 at 1083 versions, more with every
    commit. What a chunk was found to be is kept, for the key it was read with."""
    scan = _scanner()
    pats = _patterns(scan, tmp_path, ("word", "zebraquokka"), ("word", "zq"))
    hmac, asked = scan.hmac, []

    class Counted:
        def __getattr__(self, name):
            asked.append(name)
            return getattr(hmac, name)

    monkeypatch.setattr(scan, "hmac", Counted())
    text = "".join(f"line{n} of a file: my-ZebraQuokka{n}\nand zq\n" for n in range(50))
    first = scan.scan_text("a", text, KEY, pats, generic=False)
    cost = len(asked)
    second = scan.scan_text("b", "a line more\n" + text, KEY, pats, generic=False)
    assert len(first) == len(second) == 100 and all(f.startswith("b:") for f in second)
    assert cost > 100 and len(asked) - cost < cost / 10, (cost, len(asked) - cost)
    assert not scan.scan_text("c", text, b"another-key-that-is-long-enough-000", pats, generic=False)


def test_hermes_defaults_skip_only_the_generic_id_rules(tmp_path):
    """``tests/contract/hermes_defaults.json`` holds Hermes' public defaults, ids among them (a voice id of a speech
    provider): the generic uuid and id-prefix rules skip that file, in the tree and in its earlier versions; the keyed
    rules and the path rules still read it, and every other file still gets the id rules."""
    scan = _scanner()
    pats = _patterns(scan, tmp_path, ("uuid", "-".join(SYNTHETIC_UUID_PARTS)))
    name = "tests/contract/hermes_defaults.json"
    assert (ROOT / name).is_file() and scan.GENERIC_SKIP == {name: {"uuid", "id-prefix"}}
    public = "-".join(("c0ffee00", "1234", "4abc", "8def", "0123456789ab"))   # assembled, like the synthetic one
    host_path = "/" + "root" + "/notes"
    text = f'"tts.x.voice_id": ["{public}"], "y": ["{host_path}"]'
    kinds = [f.split(": ", 1)[1].split(" ", 1)[0] for f in scan.scan_text(name, text, KEY, pats,
                                                                          skip=scan.GENERIC_SKIP[name])]
    assert kinds == ["internal-path"], kinds
    assert {"uuid", "id-prefix"} <= {f.split(": ", 1)[1].split(" ", 1)[0] for f in scan.scan_text("other", text, KEY,
                                                                                                  pats)}
    private = f'"tts.x.voice_id": ["{"-".join(SYNTHETIC_UUID_PARTS)}"]'
    assert any("keyed match" in f for f in scan.scan_text(name, private, KEY, pats, skip=scan.GENERIC_SKIP[name]))


def test_hash_refuses_values_the_scanner_cannot_find():
    scan = _scanner()
    for kind, value in (("word", "Zebra Quokka"), ("snowflake", "abc"), ("path", "opt/zz"), ("word", "!!")):
        with pytest.raises(scan.ScanError):
            scan.pattern_line(KEY, kind, value)


def test_owner_is_allowed_only_inside_the_repository_slug(tmp_path, monkeypatch):
    scan = _scanner()
    monkeypatch.delenv("GITHUB_REPOSITORY_OWNER", raising=False)
    (tmp_path / "plugin.yaml").write_text(
        "homepage: https://github.com/OwnerName/ctx\n", encoding="utf-8")
    contexts = scan._owner_contexts(tmp_path)
    pats = _patterns(scan, tmp_path, ("word", "ownername"), ("word", "secretword"))
    assert not scan.scan_text("t", "https://github.com/OwnerName/ctx", KEY, pats,
                              contexts=contexts, generic=False)
    for text in ("operator OwnerName", "OwnerName/hermes-other", "ghcr.io/OwnerName/hermes-secretword",
                 "OwnerName/ctx-fork", "OwnerName/ctx.wiki"):
        assert scan.scan_text("t", text, KEY, pats, contexts=contexts, generic=False), text
    monkeypatch.setenv("GITHUB_REPOSITORY_OWNER", "SomeoneElse")
    assert scan._owner_contexts(tmp_path) == ()


def _git_repo(repo: Path, stream: str) -> None:
    """A throwaway repository from a fast-import stream (no identity configuration involved)."""
    subprocess.run(["git", "init", "-q", str(repo)], check=True, capture_output=True)
    subprocess.run(["git", "-C", str(repo), "fast-import", "--quiet"], input=stream.encode("utf-8"), check=True,
                   capture_output=True)


def _checkout(repo: Path, branch: str) -> None:
    subprocess.run(["git", "-C", str(repo), "checkout", "-q", "-f", branch], check=True, capture_output=True)


def test_history_and_extra_text_are_scanned(tmp_path, monkeypatch):
    """A value added in one commit and removed in the next is still found (PR refs keep it)."""
    scan = _scanner()
    repo = tmp_path / "repo"
    (repo / "ci").mkdir(parents=True)
    key_file = tmp_path / "key"
    key_file.write_text(KEY.decode(), encoding="utf-8")
    (repo / "ci" / "private_patterns.txt").write_text(
        scan.pattern_line(KEY, "key-check", "-") + "\n" + scan.pattern_line(KEY, "word", "zebraquokka") + "\n",
        encoding="utf-8")
    # Two commits built with fast-import (a throwaway repository; no identity configuration involved).
    patterns_blob = (repo / "ci" / "private_patterns.txt").read_text(encoding="utf-8")

    def commit(mark, text, parent=None):
        body = [f"commit refs/heads/main", f"mark :{mark}", "committer Test <test@example.invalid> 0 +0000",
                "data 4", "test"]
        if parent:
            body.append(f"from :{parent}")
        for name, data in (("notes.txt", text), ("ci/private_patterns.txt", patterns_blob)):
            raw = data.encode("utf-8")
            body += [f"M 100644 inline {name}", f"data {len(raw)}", data]
        return "\n".join(body) + "\n"

    _git_repo(repo, commit(1, "the zebraquokka was here\n") + commit(2, "nothing to see\n", parent=1))
    _checkout(repo, "main")
    monkeypatch.setattr(scan, "PATTERNS", repo / "ci" / "private_patterns.txt")
    assert scan.main(["--root", str(repo), "--key-file", str(key_file)]) == 1
    assert scan.main(["--root", str(repo), "--key-file", str(key_file), "--no-history"]) == 0
    monkeypatch.setenv("PR_TEXT", "Title mentions ZebraQuokka")
    assert scan.main(["--root", str(repo), "--key-file", str(key_file), "--no-history",
                      "--text-env", "PR_TEXT"]) == 1


def test_scan_inside_a_larger_repository_covers_the_plugin_directory_only(tmp_path, monkeypatch):
    """In the ctx repository the plugin lives in a subdirectory: its files, their history and the messages of
    the commits that touch it are scanned; files elsewhere and commits that touch only other paths are not."""
    scan = _scanner()
    repo = tmp_path / "repo"
    plugin = repo / "integrations" / "plug"
    key_file = tmp_path / "key"
    key_file.write_text(KEY.decode(), encoding="utf-8")
    patterns = scan.pattern_line(KEY, "key-check", "-") + "\n" + scan.pattern_line(KEY, "word", "zebraquokka") + "\n"
    steps = (  # (branch, message, {path: text}); each branch continues the one before it
        ("a", "start", {"integrations/plug/ci/private_patterns.txt": patterns,
                        "integrations/plug/notes.txt": "nothing to see\n", "elsewhere.txt": "a zebraquokka\n"}),
        ("b", "the zebraquokka elsewhere", {"elsewhere.txt": "the zebraquokka again\n"}),
        ("c", "notes", {"integrations/plug/notes.txt": "a zebraquokka inside\n"}),
        ("d", "clean notes", {"integrations/plug/notes.txt": "nothing to see\n"}),
        ("e", "mentions ZebraQuokka", {"integrations/plug/notes.txt": "still nothing\n"}),
    )
    stream = []
    for mark, (branch, message, files) in enumerate(steps, 1):
        body = [f"commit refs/heads/{branch}", f"mark :{mark}", "committer Test <test@example.invalid> 0 +0000",
                f"data {len(message.encode())}", message]
        if mark > 1:
            body.append(f"from :{mark - 1}")
        for name, data in files.items():
            raw = data.encode("utf-8")
            body += [f"M 100644 inline {name}", f"data {len(raw)}", data]
        stream.append("\n".join(body) + "\n")
    _git_repo(repo, "".join(stream))
    monkeypatch.setattr(scan, "PATTERNS", plugin / "ci" / "private_patterns.txt")

    def run(branch, *extra):
        _checkout(repo, branch)
        return scan.main(["--root", str(plugin), "--key-file", str(key_file), *extra])

    assert run("b") == 0                    # the word only outside the plugin, in a file and a commit message
    assert scan.repo_prefix(plugin) == "integrations/plug/"
    assert run("c", "--no-history") == 1    # now inside the plugin's tree
    assert run("d", "--no-history") == 0
    assert run("d") == 1                    # an earlier version of a plugin file still carries it
    assert run("e", "--no-history") == 1    # message of a commit that touches the plugin
    assert scan.repo_prefix(repo) == "" and scan._scope(repo) == []


def test_files_of_the_plugin_outside_its_directory_are_scanned_with_also(tmp_path, monkeypatch):
    """The plugin owns files outside its directory (its workflows, its banner): ``--also`` adds each of them
    (path from the repository top) to the scan: the file, its earlier versions and the messages of commits that
    touch it. A path without tracked files is an error, never a silent pass."""
    scan = _scanner()
    repo = tmp_path / "repo"
    plugin = repo / "integrations" / "plug"
    key_file = tmp_path / "key"
    key_file.write_text(KEY.decode(), encoding="utf-8")
    patterns = scan.pattern_line(KEY, "key-check", "-") + "\n" + scan.pattern_line(KEY, "word", "zebraquokka") + "\n"
    workflow, banner = ".github/workflows/plug.yml", "assets/plug.webp"
    steps = (  # (branch, message, {path: text}); each branch continues the one before it
        ("a", "start", {"integrations/plug/ci/private_patterns.txt": patterns,
                        "integrations/plug/notes.txt": "nothing to see\n", workflow: "on: push\n",
                        banner: "RIFF....WEBP"}),
        ("b", "workflow", {workflow: "name: zebraquokka\n"}),
        ("c", "clean workflow", {workflow: "on: push\n"}),
        ("d", "the zebraquokka in a message", {workflow: "on: pull_request\n"}),
        ("e", "banner", {banner: "RIFF....WEBPEXIF artist=ZebraQuokka"}),
    )
    stream = []
    for mark, (branch, message, files) in enumerate(steps, 1):
        body = [f"commit refs/heads/{branch}", f"mark :{mark}", "committer Test <test@example.invalid> 0 +0000",
                f"data {len(message.encode())}", message]
        if mark > 1:
            body.append(f"from :{mark - 1}")
        for name, data in files.items():
            raw = data.encode("utf-8")
            body += [f"M 100644 inline {name}", f"data {len(raw)}", data]
        stream.append("\n".join(body) + "\n")
    _git_repo(repo, "".join(stream))
    monkeypatch.setattr(scan, "PATTERNS", plugin / "ci" / "private_patterns.txt")

    def run(branch, *extra):
        _checkout(repo, branch)
        return scan.main(["--root", str(plugin), "--key-file", str(key_file), *extra])

    also = ("--also", workflow, "--also", banner)
    assert run("b") == 0 and run("b", *also) == 1                            # the file itself
    assert run("c", "--no-commits") == 0 and run("c", "--no-commits", *also) == 1  # an earlier version of it
    assert run("d", "--no-history") == 0 and run("d", "--no-history", *also) == 1  # a commit touching it
    assert run("e", "--no-history", "--no-commits", "--also", banner) == 1  # metadata in the banner
    assert run("e", "--no-history", "--no-commits", "--also", workflow) == 0
    assert run("e", "--also", "assets/missing.webp") == 2


def test_the_scanners_exemptions_hold_for_the_plugins_own_files_only(tmp_path, monkeypatch):
    """The exemptions name files of the plugin (``GENERIC_SKIP``, ``GENERIC_EXEMPT``, the pattern file's hash lines,
    the skipped history of the scanner and its pattern file). A file of the same name elsewhere in the repository,
    added with ``--also``, gets none of them: neither as it is nor in its earlier versions."""
    scan = _scanner()
    repo = tmp_path / "repo"
    plugin = repo / "integrations" / "plug"
    key_file = tmp_path / "key"
    key_file.write_text(KEY.decode(), encoding="utf-8")
    patterns = scan.pattern_line(KEY, "key-check", "-") + "\n" + scan.pattern_line(KEY, "word", "zebraquokka") + "\n"
    public = "-".join(SYNTHETIC_UUID_PARTS)       # no pattern names it: only the generic uuid rule reports it
    fixture, scanner = "tests/contract/hermes_defaults.json", "ci/private_scan.py"
    pattern_file = "ci/private_patterns.txt"
    steps = (  # (branch, message, {path: text}); each branch continues the one before it
        ("a", "start", {f"integrations/plug/{pattern_file}": patterns,
                        f"integrations/plug/{fixture}": f'{{"voice_id": ["{public}"]}}\n',
                        fixture: f'{{"id": "{public}"}}\n', scanner: f"ID = '{public}'\n",
                        pattern_file: "word 11 zebraquokka\n"}),
        ("b", "clean", {fixture: "{}\n", scanner: "ID = ''\n", pattern_file: "# nothing\n"}),
    )
    stream = []
    for mark, (branch, message, files) in enumerate(steps, 1):
        body = [f"commit refs/heads/{branch}", f"mark :{mark}", "committer Test <test@example.invalid> 0 +0000",
                f"data {len(message.encode())}", message]
        if mark > 1:
            body.append(f"from :{mark - 1}")
        for name, data in files.items():
            raw = data.encode("utf-8")
            body += [f"M 100644 inline {name}", f"data {len(raw)}", data]
        stream.append("\n".join(body) + "\n")
    _git_repo(repo, "".join(stream))
    monkeypatch.setattr(scan, "PATTERNS", plugin / "ci" / "private_patterns.txt")

    def run(branch, *extra):
        _checkout(repo, branch)
        return scan.main(["--root", str(plugin), "--key-file", str(key_file), "--no-commits", *extra])

    got, wanted = {}, {}
    for outside in (fixture, scanner, pattern_file):
        got[outside, "as it is"] = run("a", "--no-history", "--also", outside)
        got[outside, "removed"] = run("b", "--no-history", "--also", outside)
        got[outside, "earlier version"] = run("b", "--also", outside)
        wanted.update({(outside, "as it is"): 1, (outside, "removed"): 0, (outside, "earlier version"): 1})
    # the plugin's own fixture keeps its exemption, also when --also names it from the repository top
    got["own fixture"], got["own fixture with --also"] = run("a"), run("a", "--also", f"integrations/plug/{fixture}")
    wanted.update({"own fixture": 0, "own fixture with --also": 0})
    assert got == wanted


def test_binary_files_are_scanned_whole_and_short_words_only_in_their_text_fields(tmp_path):
    """An image is read whole (latin-1) for every rule but the short words: its compressed data holds short letter
    pairs at random, which the short-word rule would report. Short words are looked for in its text fields:
    printable ASCII runs of six characters or more, and UTF-16 runs."""
    scan = _scanner()
    pats = _patterns(scan, tmp_path, ("word", "zq"), ("word", "zebraquokka"), ("word", "quok"))

    def hits(name, data):
        return [f for text, short in scan.blob_texts(name, data)
                for f in scan.scan_text(name, text, KEY, pats, generic=False, short_words=short)]

    assert hits("notes.txt", b"\x00\x01zq\x02")                          # text: every token counts
    assert not hits("banner.webp", b"RIFF\x00\x01zq\x02\x9cZq\x00")       # chance bytes in image data
    assert hits("banner.webp", b"RIFF\x00\x00XMP artist zq\x00")          # an ASCII text field
    assert hits("banner.webp", b"RIFF\x00XPAuthor\x00\x00" + "zq".encode("utf-16-le") + b"\x00\x00")  # EXIF XP*
    assert hits("doc.pdf", b"/Author (\xfe\xff" + "zq".encode("utf-16-be") + b")")
    assert hits("banner.webp", b"RIFF\x00\x00quok\x00")                   # four letters and more: anywhere
    assert hits("banner.webp", b"RIFF\x00EXIF\x00ZebraQuokka\x00")
    assert hits("banner.webp", "z\x00e\x00b\x00r\x00a\x00q\x00u\x00o\x00k\x00k\x00a\x00".encode("latin-1"))


def test_scanner_refuses_to_run_without_key(monkeypatch):
    monkeypatch.delenv("DSP_PRIVATE_SCAN_KEY", raising=False)
    result = subprocess.run([sys.executable, str(ROOT / "ci" / "private_scan.py"), "--no-commits"],
                            capture_output=True, text=True, env={k: v for k, v in os.environ.items()
                                                                 if k != "DSP_PRIVATE_SCAN_KEY"})
    assert result.returncode == 2 and "key" in result.stderr


@pytest.mark.skipif(not os.environ.get("DSP_PRIVATE_SCAN_KEY"), reason="needs the scan key (CI secret)")
def test_private_scan_is_clean():
    result = subprocess.run([sys.executable, str(ROOT / "ci" / "private_scan.py"), "--root", str(ROOT)],
                            capture_output=True, text=True)
    assert result.returncode == 0, result.stdout + result.stderr
