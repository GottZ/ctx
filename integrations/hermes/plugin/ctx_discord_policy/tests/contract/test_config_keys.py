"""Every key the tested Hermes knows is classified by the member-profile allowlist (``dsp/managed/allowed.py``).

``DEFAULT_CONFIG`` of the Hermes under test: each top-level key, and each key of a mixed block (one with rules
below it: ``agent``, ``gateway``, ``memory``, ...), is required, allowed, locked, or deliberately not classified
(``UNCLASSIFIED_KNOWN``). A key a newer Hermes adds turns this test red: the daily upstream run reports it as a
security finding (``ci/compat_report.py``), while member profiles that carry the key stay closed until someone
classifies it. Hermes' platform names must be in the allowlist's own list, which locks a bot of the profile's own.

A rule covers everything below it, and a rule's reason can hang on a default value: the test above sees neither a key
Hermes adds below a rule nor a changed default. ``hermes_defaults.json`` holds every key and default value the
allowlist was checked against; a key or a value of the tested Hermes that is not in it turns
``test_every_default_of_hermes_is_one_the_allowlist_was_checked_against`` red, with the list. After classifying
them: ``<hermes checkout>/.venv/bin/python -I tests/contract/test_config_keys.py <hermes checkout> <its tag or
commit>`` adds that Hermes' keys and values to the file.
"""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any, Mapping

REVIEWED = Path(__file__).resolve().with_name("hermes_defaults.json")


def _mixed(top: str) -> bool:
    from dsp.managed import allowed

    patterns = [r.pattern for r in allowed.RULES + allowed._platform_rules(allowed.PLATFORMS)]
    patterns += list(allowed.REQUIRED_VALUES)
    return any(len(p) > 1 and p[0] == top for p in patterns)


def _covered(path: str) -> bool:
    from dsp.managed import allowed

    return allowed.classify(path) != allowed.UNCLASSIFIED or allowed.is_known_unclassified(path)


def unclassified_defaults(defaults: Mapping[str, Any]) -> list[str]:
    """The keys of ``defaults`` the allowlist does not classify, sorted. A mixed block given as a mapping is looked
    at key by key also where a rule covers the block's own path: ``model`` is allowed as a plain name
    (``model: <name>``, an exact rule), which says nothing about a key Hermes adds below it."""
    missing = []
    for key, value in defaults.items():
        if _mixed(key) and isinstance(value, dict):
            missing += [f"{key}.{sub}" for sub in value if not _covered(f"{key}.{sub}")]
        elif _covered(key):
            continue
        elif not (_mixed(key) and value in (None, "", {}, [])):
            missing.append(key)
    return sorted(missing)


def leaves(config: Mapping[str, Any], prefix: tuple[str, ...] = ()) -> dict[str, Any]:
    """Every leaf of ``config`` as dotted path -> value; an empty mapping is a leaf, a list one value (as the
    allowlist reads them)."""
    out: dict[str, Any] = {}
    for key, value in config.items():
        path = prefix + (str(key),)
        if isinstance(value, Mapping) and value:
            out.update(leaves(value, path))
        else:
            out[".".join(path)] = value
    return out


def _canon(value: Any) -> str:
    return json.dumps(value, sort_keys=True, default=repr)


def _short(value: Any) -> str:
    text = _canon(value)
    return text if len(text) <= 60 else text[:57] + "..."


def drift(defaults: Mapping[str, Any], reviewed: Mapping[str, list]) -> list[str]:
    """The keys of ``defaults`` that ``reviewed`` (path -> the default values looked at) does not hold, and those
    whose default is none of the values looked at, sorted. A key Hermes drops is not listed: it narrows what a
    profile can carry, and a renamed key is listed under its new name."""
    out = []
    for path, value in sorted(leaves(defaults).items()):
        seen = reviewed.get(path)
        if seen is None:
            out.append(f"{path} (new: {_short(value)})")
        elif _canon(value) not in {_canon(v) for v in seen}:
            out.append(f"{path} ({_short(seen[-1])} -> {_short(value)})")
    return out


def test_every_default_of_hermes_is_one_the_allowlist_was_checked_against(hermes):
    from hermes_cli.config import DEFAULT_CONFIG

    snapshot = json.loads(REVIEWED.read_text(encoding="utf-8"))
    found = drift(DEFAULT_CONFIG, snapshot["defaults"])
    hermes.write_report("config-defaults", {"drift": found, "checked_against": snapshot["refs"]})
    assert not found, (f"{len(found)} keys or default values of Hermes' DEFAULT_CONFIG the member-profile allowlist "
                       "was not checked against: " + "; ".join(found) + " (read each in Hermes, classify it in "
                       "dsp/managed/allowed.py, then add them to tests/contract/hermes_defaults.json)")


def test_red_a_key_below_a_rule_and_a_changed_default_are_reported():
    reviewed = {"voice.grok_live.discord": [False], "plugins.auto_apply": [False, True], "a.list": [["x"]],
                "b": [{}]}
    assert drift({"voice": {"grok_live": {"discord": False}}, "plugins": {"auto_apply": True},
                  "a": {"list": ["x"]}, "b": {}}, reviewed) == []
    assert drift({"voice": {"grok_live": {"discord": True, "new_knob": 1}}, "plugins": {"auto_apply": True},
                  "a": {"list": ["x", "y"]}, "b": {"c": 1}}, reviewed) == [
        'a.list (["x"] -> ["x", "y"])', "b.c (new: 1)", "voice.grok_live.discord (false -> true)",
        "voice.grok_live.new_knob (new: 1)"]


def test_every_key_of_hermes_defaults_is_classified(hermes):
    from hermes_cli.config import DEFAULT_CONFIG

    missing = unclassified_defaults(DEFAULT_CONFIG)
    hermes.write_report("config-keys", {"unclassified": missing, "top_level": len(DEFAULT_CONFIG)})
    assert not missing, ("keys of Hermes' DEFAULT_CONFIG the member-profile allowlist does not classify (add them to "
                         "dsp/managed/allowed.py): " + ", ".join(missing))


def test_red_a_new_key_is_reported():
    from hermes_cli.config import DEFAULT_CONFIG

    widened = {**DEFAULT_CONFIG, "brand_new_feature": {"command": "x"},
               "agent": {**DEFAULT_CONFIG["agent"], "brand_new_knob": 1},
               # a block whose own path a rule covers (model: <name>), given as a mapping with a key nobody classified
               "model": {"default": "m", "provider": "p", "brand_new_knob": 1}}
    # A key of the tested Hermes that is not classified yet is the test above's finding, not this one's.
    known = set(unclassified_defaults(DEFAULT_CONFIG))
    added = [key for key in unclassified_defaults(widened) if key not in known]
    assert added == ["agent.brand_new_knob", "brand_new_feature", "model.brand_new_knob"]


def test_every_block_with_a_rule_on_its_own_path_and_rules_below_it_is_looked_at_key_by_key():
    """The same class as ``model``: each block the allowlist covers at its own path and has rules below has its
    keys looked at one by one when Hermes gives it as a mapping (a locked block reports none: its rule covers every
    key below it)."""
    from dsp.managed import allowed

    for rule in allowed.RULES:
        top = rule.pattern[0]
        if len(rule.pattern) != 1 or not _mixed(top) or top == "*":
            continue
        found = unclassified_defaults({top: {"brand_new_knob": 1}})
        if rule.cls == allowed.LOCKED and not rule.exact:
            assert found == [], (top, found)
        else:
            assert found == [f"{top}.brand_new_knob"], (top, found)


def test_every_platform_hermes_names_is_known_to_the_allowlist():
    from gateway.config import Platform

    from dsp.managed import allowed

    names = {str(p.value) for p in Platform}
    assert names <= allowed.PLATFORMS, sorted(names - allowed.PLATFORMS)
    assert all(allowed.classify(f"{name}.enabled") == allowed.LOCKED for name in names)


def _names_hermes_takes_as_platforms() -> set[str]:
    """Every name ``Platform(key)`` resolves, read here from Hermes' own sources: the members, the bundled platform
    plugins by directory and manifest name (``_missing_``), the platforms that left core and their old keys, and the
    names the platform registry knows once Hermes' plugins are discovered."""
    from gateway.config import Platform

    names = {str(m.value) for m in Platform.__members__.values()}
    scan = getattr(Platform, "_bundled_plugin_platforms", None) or Platform._scan_bundled_plugin_platforms
    dirs, aliases = scan()
    names |= set(dirs) | set(aliases)
    try:
        from hermes_cli.left_core_migration import LEFT_CORE
        names |= {row.platform for row in LEFT_CORE if row.platform}
        from hermes_cli.left_core_migration import retired_platform_keys
        names |= set(retired_platform_keys())
    except ImportError:
        pass
    from hermes_cli.plugins import discover_plugins

    discover_plugins()
    from gateway.platform_registry import platform_registry

    names |= set(platform_registry.registered_names())
    return {str(n).strip().lower() for n in names}


def test_every_name_hermes_takes_as_a_platform_is_on_the_allowlists_list_and_has_its_block_locked(hermes):
    """Bundled platform plugins (irc, teams, line, google_chat, ...) are no ``Platform`` members on Hermes 1.0 and
    newer, yet ``Platform(key)`` takes them, by directory and by manifest name. The allowlist's own list must hold
    every such name (a new one turns this red), and the check's reading of the running Hermes
    (``hermes_api.platform_names``) must find each one."""
    from dsp import hermes_api
    from dsp.managed import allowed

    names = _names_hermes_takes_as_platforms()
    hermes.write_report("platform-names", {"names": sorted(names)})
    assert names <= allowed.PLATFORMS, sorted(names - allowed.PLATFORMS)
    assert names <= hermes_api.platform_names(), sorted(names - hermes_api.platform_names())
    for name in sorted(names):
        for path in (f"{name}.enabled", f"{name}.token", f"{name}.anything", f"gateway.{name}",
                     f"gateway.{name.upper()}.enabled"):
            assert allowed.classify(path) == allowed.LOCKED, path


def test_every_toolset_hermes_reads_as_use_of_a_feature_that_left_its_core_is_refused(hermes, tmp_path):
    """Hermes counts a home as using a feature that left its core when a row of ``platform_toolsets`` (not the
    feature's own platform's) or the top-level ``toolsets`` selects one of its toolsets, and installs the feature's
    plugin into the home. Every toolset Hermes knows, and every name of its left-core rows, is tried in both places
    with Hermes' own predicates: each one that counts must be refused by the allowlist (a new one turns this red)."""
    from dsp.managed import allowed

    try:
        from hermes_cli.left_core_migration import LEFT_CORE, feature_in_use
    except ModuleNotFoundError as exc:                  # a Hermes without the mechanism; any other failure is red
        if exc.name != "hermes_cli.left_core_migration":
            raise
        return
    candidates = set(allowed.LEFT_CORE_TOOLSETS)
    for row in LEFT_CORE:
        candidates |= {row.plugin, *getattr(row, "toolsets", ()), *getattr(row, "legacy_toolsets", ()),
                       *getattr(row, "replaces_toolsets", ())}
        if row.platform:
            candidates |= {row.platform, f"hermes-{row.platform}"}
    try:
        from toolsets import TOOLSETS
        candidates |= set(TOOLSETS)
    except Exception:
        pass
    home = tmp_path / "left-core-home"
    home.mkdir()
    counted = set()
    for name in sorted(candidates):
        for config in ({"platform_toolsets": {"cli": [name]}}, {"toolsets": [name]}):
            (home / "config.yaml").write_text(json.dumps(config), encoding="utf-8")
            if any(feature_in_use(row, home, process_env=False) for row in LEFT_CORE):
                counted.add(name)
    hermes.write_report("left-core-toolsets", {"counted": sorted(counted), "tried": len(candidates)})
    assert counted <= set(allowed.LEFT_CORE_TOOLSETS), sorted(counted - set(allowed.LEFT_CORE_TOOLSETS))
    for name in counted:
        refused = allowed.findings({"toolsets": [name]}, context=allowed.Context(workspace="/w"))
        assert ("toolsets", allowed.LOCKED) in {(f.path, f.kind) for f in refused}, name
    # The feature's own platform's row, which the allowlist lets through as Hermes does (_toolset_listed's
    # own_platform): if Hermes counts it as use, the allowlist must refuse it there too.
    for name, row in sorted(allowed.LEFT_CORE_TOOLSETS.items()):
        if not row:
            continue
        (home / "config.yaml").write_text(json.dumps({"platform_toolsets": {row: [name]}}), encoding="utf-8")
        counts = any(feature_in_use(feature, home, process_env=False) for feature in LEFT_CORE)
        found = allowed.findings({"platform_toolsets": {row: [name]}}, context=allowed.Context(workspace="/w"))
        assert not counts or (f"platform_toolsets.{row}", allowed.LOCKED) in {(f.path, f.kind) for f in found}, \
            (name, row)


def test_the_gateway_blocks_hermes_reads_as_its_own_settings_are_no_platform_blocks_for_the_check(hermes):
    """``gateway.<key>`` with settings is locked as the block of a platform the check may not know, except where
    Hermes reads the key as a gateway setting of its own (``gateway/config_loader.py:_TOPLEVEL_BRIDGE``: ``stt``,
    ``streaming``, ...): those keep the class they have (a new one turns this red until it is looked at)."""
    from gateway.config_loader import _TOPLEVEL_BRIDGE

    from dsp.managed import allowed

    rules = allowed.rules_for()
    keys = {row[0] for row in _TOPLEVEL_BRIDGE}
    assert keys <= allowed.GATEWAY_SETTINGS, sorted(keys - allowed.GATEWAY_SETTINGS)
    assert not [k for k in keys if rules.may_be_a_platform_block(("gateway", k), {"brand_new_knob": 1})]


def test_every_env_name_hermes_declares_for_a_platform_is_locked(hermes):
    """The ``.env`` names Hermes declares for a platform, read here from its own sources (each shipped platform
    plugin's manifest, the registry's ``required_env`` once its plugins are discovered, the left-core rows that ship a
    platform): each one is one the check's reading of the running Hermes finds (``hermes_api.platform_env_names``)
    and locks, also with an operator's entry."""
    from utils import fast_safe_load

    from dsp import hermes_api
    from dsp.managed import allowed, restricted

    declared: set[str] = set()
    # the manifests as Hermes selects them (plugin.yaml, else plugin.yml: hermes_cli/config.py:_platform_manifest_paths)
    try:
        from hermes_cli.config import _platform_manifest_paths

        manifests = sorted(path for _name, path, _kind, _st in _platform_manifest_paths(source="bundled") if path)
    except (ImportError, TypeError):
        manifests = sorted(m for folder in (hermes.src / "plugins" / "platforms").iterdir() if folder.is_dir()
                           for m in [next((folder / n for n in ("plugin.yaml", "plugin.yml")
                                           if (folder / n).is_file()), None)] if m is not None)
    assert manifests, "Hermes ships no platform plugin manifest: the comparison would show nothing"
    for manifest in manifests:
        data = fast_safe_load(manifest.read_text(encoding="utf-8")) or {}
        for key in ("requires_env", "optional_env"):
            for item in data.get(key) or ():
                name = item.get("name") if isinstance(item, dict) else item
                if isinstance(name, str) and name.strip():
                    declared.add(name.strip())
    from hermes_cli.plugins import discover_plugins

    discover_plugins()
    from gateway.platform_registry import platform_registry

    declared |= set(platform_registry.required_env_names())
    try:
        from hermes_cli.left_core_migration import LEFT_CORE
        declared |= {n for row in LEFT_CORE if row.platform for n in (*row.enable_env, *row.secret_env,
                                                                       *row.private_env)}
    except ModuleNotFoundError as exc:
        if exc.name != "hermes_cli.left_core_migration":
            raise
    hermes.write_report("platform-env-names", {"declared": sorted(declared)})
    assert declared <= hermes_api.platform_env_names(), sorted(declared - hermes_api.platform_env_names())
    context = allowed.EnvContext(*restricted.env_categories())
    for name in sorted(declared):
        found = allowed.env_findings({name: "x"}, context=context, unlocked=[f"env:{name}"])
        assert [(f.path, f.kind) for f in found] == [(f"env:{name}", allowed.LOCKED)], name


# One platform default in YAML spellings Hermes' catalog loader takes (the review bot's point 1 on PR #714 at 118a66f9:
# the check looked for a raw line ``category: platform`` and parsed only entries that had one).
CATALOG_SPELLINGS = {
    "plain": "category: platform\n",
    "quoted_key": '"category": platform\n',
    "single_quoted_key_and_value": "'category': 'platform'\n",
    "space_before_colon": "category : platform\n",
    "anchor_and_alias": "kind_of: &kind platform\ncategory: *kind\n",
    "hex_escape": 'category: "plat\\x66orm"\n',
    "unicode_escape": 'category: "\\u0070latform"\n',
    "escaped_line_break": 'category: "plat\\\n  form"\n',
    "complex_key": "? category\n: platform\n",
    "merge_key": "<<: {category: platform}\n",
    "byte_order_mark_first_line": "\ufeffcategory: platform\n",
    "flow_mapping": None,
}


def _catalog_entry(name: str, spelling: str) -> str:
    env = f"{name.upper().replace('-', '_')}_KEY"
    if spelling == "flow_mapping":
        return (f"{{name: {name}, repo: 'https://example.invalid/{name}', sha: {'a' * 40}, tier: official, "
                f"category: platform, default: true, capabilities: {{requires_env: [{env}]}}}}\n")
    body = (f"name: {name}\nrepo: https://example.invalid/{name}\nsha: {'a' * 40}\ntier: official\ndefault: true\n"
            f"capabilities:\n  requires_env: [{env}]\n")
    text = CATALOG_SPELLINGS[spelling]
    return text + body if text.startswith("\ufeff") else body + text


def test_every_platform_default_hermes_catalog_loader_takes_has_its_env_names_locked(hermes, tmp_path, monkeypatch):
    """The ``.env`` names of a catalog platform default (the gateway installs it into a profile that sets them,
    ``hermes_cli/catalog_platforms.py``) as Hermes' own loader reads the entries (``plugin_catalog.load_catalog``:
    parse, then ``entry_from_mapping``): in the shipped catalog, and in a catalog of one entry per YAML spelling that
    loader takes. Each one Hermes loads as a platform default is one the check's reading finds and locks, also with
    an operator's entry. Red before: the check parsed only entries with a raw line ``category: platform``."""
    from hermes_cli.plugin_catalog import load_catalog

    from dsp import hermes_api
    from dsp.managed import allowed, restricted

    shipped = {name for entry in load_catalog() if entry.category == "platform" and entry.default
               for name in entry.capabilities.requires_env}
    hermes.write_report("catalog-platform-default-env", {"shipped": sorted(shipped)})
    assert shipped <= hermes_api.platform_env_names(), sorted(shipped - hermes_api.platform_env_names())
    catalog = tmp_path / "plugin-catalog"
    catalog.mkdir()
    for spelling in CATALOG_SPELLINGS:
        name = f"chat-{spelling.replace('_', '-')}"
        (catalog / f"{name}.yaml").write_text(_catalog_entry(name, spelling), encoding="utf-8")
    loaded = {entry.name: entry for entry in load_catalog(catalog)}
    assert set(loaded) == {f"chat-{s.replace('_', '-')}" for s in CATALOG_SPELLINGS}, sorted(loaded)
    monkeypatch.setattr(hermes_api, "project_root", lambda: tmp_path)      # the catalog above as Hermes' own
    monkeypatch.delenv("HERMES_BUNDLED_PLUGINS", raising=False)
    context = allowed.EnvContext(*restricted.env_categories())
    for name, entry in sorted(loaded.items()):
        assert entry.category == "platform" and entry.default, name          # Hermes: a platform default
        assert entry.capabilities.requires_env, name
        for env in entry.capabilities.requires_env:
            found = allowed.env_findings({env: "x"}, context=context, unlocked=[f"env:{env}"])
            assert [(f.path, f.kind) for f in found] == [(f"env:{env}", allowed.LOCKED)], (name, env)


CATALOG_DEFAULTS = ["true", "1", "'true'", "yes", "'>=0.1'", "'>=99.0'", "'<0.1'", "'>=0.1,<99'", "''", "null",
                    "false", "'0.1'", "'>=0.1,'", "'>= 0.1rc1'"]


def test_a_catalog_platform_entry_is_a_default_for_the_check_only_where_hermes_makes_it_one(hermes, tmp_path):
    """The review bot's point 2 on PR #714 at 118a66f9: Hermes' loader makes an entry a default only for the boolean
    ``true`` or a version spec the running Hermes satisfies, in tier official or verified (``entry_from_mapping``:
    ``_default_here`` and the tier; 0.23.2 takes only ``true``). The check locks the ``.env`` names of exactly those
    where it can read the running version (``hermes_api.running_hermes_version``, 1.0.4 to main), and never fewer:
    where it cannot (0.23.2) a version spec counts. Red before: every truthy ``default`` counted, in any tier."""
    from hermes_cli.plugin_catalog import load_catalog

    from dsp import hermes_api

    catalog = tmp_path / "plugin-catalog"
    catalog.mkdir()
    for number, default in enumerate(CATALOG_DEFAULTS):
        for tier in ("official", "community"):
            name = f"chat-{number}-{tier}"
            (catalog / f"{name}.yaml").write_text(
                f"name: {name}\nrepo: https://example.invalid/{name}\nsha: {'a' * 40}\ntier: {tier}\n"
                f"category: platform\ndefault: {default}\ncapabilities:\n  requires_env: [KEY_{number}_{tier.upper()}]\n",
                encoding="utf-8")
    entries = load_catalog(catalog)
    assert len(entries) == 2 * len(CATALOG_DEFAULTS), sorted(e.name for e in entries)
    hermes_defaults = {env for e in entries if e.category == "platform" and e.default
                       for env in e.capabilities.requires_env}
    ours = set(hermes_api._catalog_platform_default_env(catalog))
    version = hermes_api.running_hermes_version()
    hermes.write_report("catalog-defaults", {"version": version, "hermes": sorted(hermes_defaults),
                                             "check": sorted(ours)})
    assert hermes_defaults <= ours, sorted(hermes_defaults - ours)             # never a default left unlocked
    from hermes_yaml import safe_load

    specs = {f"KEY_{n}_OFFICIAL" for n, d in enumerate(CATALOG_DEFAULTS)
             if isinstance(safe_load(f"d: {d}")["d"], str) and hermes_api.catalog_default_written(safe_load(f"d: {d}")["d"])}
    # beyond Hermes' own: only a version spec (Hermes 0.23.2 reads none; a version the plugin cannot read: not judged)
    assert ours - hermes_defaults <= specs, sorted(ours - hermes_defaults - specs)
    if version is not None and "KEY_4_OFFICIAL" in hermes_defaults:          # this Hermes judges a spec: the same
        assert ours == hermes_defaults, sorted(ours - hermes_defaults)


def test_a_shipped_platform_adapter_may_be_enabled_by_the_names_hermes_gives_it(hermes, tmp_path, monkeypatch):
    """The ``plugins.enabled`` entries that name a platform adapter Hermes ships are its registry key and its
    manifest's name, as Hermes parses the manifest (``plugins_manifest.parse_manifest_file``, under the ``platforms``
    prefix): for every shipped one, and for manifests in other YAML spellings, the check allows exactly those."""
    from hermes_cli.plugins_manifest import parse_manifest_file

    from dsp import hermes_api
    from dsp.managed import restricted

    def hermes_names(root: Path) -> set[str]:
        out: set[str] = set()
        for folder in sorted(p for p in (root / "plugins" / "platforms").iterdir() if p.is_dir()):
            manifest = hermes_api.plugin_manifest(folder)
            parsed = parse_manifest_file(manifest, folder, "bundled", "platforms") if manifest else None
            if parsed is not None:
                out |= {getattr(parsed, "key", "") or f"platforms/{folder.name}", parsed.name}
        return out

    shipped = hermes_names(hermes.src)
    assert shipped and shipped == restricted.bundled_platform_plugins(), \
        sorted(shipped ^ restricted.bundled_platform_plugins())
    root = tmp_path / "hermes"
    for folder, text in (("quoted", '"name": quoted-platform\nkind: platform\n'),
                         ("flow", "{name: flow-platform, kind: platform}\n"),
                         ("escaped", 'name: "esc\\x61ped-platform"\n'),
                         ("nameless", "kind: platform\n"),
                         ("two_documents", "name: first-platform\n---\nname: second-platform\n")):
        (root / "plugins" / "platforms" / folder).mkdir(parents=True)
        (root / "plugins" / "platforms" / folder / "plugin.yaml").write_text(text, encoding="utf-8")
    monkeypatch.setattr(hermes_api, "project_root", lambda: root)
    monkeypatch.delenv("HERMES_BUNDLED_PLUGINS", raising=False)
    assert restricted.bundled_platform_plugins() == hermes_names(root)


def _hermes_bundled_plugins_dir() -> Path:
    """Hermes' own resolver of its shipped plugins folder (``plugin_identity.bundled_plugins_dir``; on 0.23.2
    ``plugins.get_bundled_plugins_dir``)."""
    try:
        from hermes_cli.plugin_identity import bundled_plugins_dir
    except ImportError:
        from hermes_cli.plugins import get_bundled_plugins_dir as bundled_plugins_dir
    return Path(bundled_plugins_dir())


def test_a_platform_adapter_hermes_ships_outside_its_project_folder_is_found_where_hermes_finds_it(hermes, tmp_path,
                                                                                                  monkeypatch):
    """The review bot's point 3 on PR #714 at 118a66f9: with ``HERMES_BUNDLED_PLUGINS`` (a Nix wrapper, a packaged
    install) Hermes finds its shipped plugins outside its project folder, and a member profile may name an adapter
    there in ``plugins.enabled``. The check reads the adapters, and the file of its ``ambient_silence`` probe, where
    Hermes' own resolver points. Red before: the project folder was read."""
    import shutil

    from dsp import capabilities
    from dsp.managed import restricted

    store = tmp_path / "store" / "plugins"
    shutil.copytree(_hermes_bundled_plugins_dir() / "platforms", store / "platforms", symlinks=True)
    (store / "platforms" / "xmpp").mkdir()
    (store / "platforms" / "xmpp" / "__init__.py").write_text("", encoding="utf-8")
    (store / "platforms" / "xmpp" / "plugin.yaml").write_text("name: xmpp-platform\nkind: platform\n",
                                                               encoding="utf-8")
    monkeypatch.setenv("HERMES_BUNDLED_PLUGINS", str(store))
    assert _hermes_bundled_plugins_dir() == store                              # Hermes looks there now
    from hermes_cli.plugins_manifest import parse_manifest_file

    parsed = parse_manifest_file(store / "platforms" / "xmpp" / "plugin.yaml", store / "platforms" / "xmpp",
                                 "bundled", "platforms")
    assert {getattr(parsed, "key", "") or "platforms/xmpp", parsed.name} <= restricted.bundled_platform_plugins()
    shipped_silence = (store / "platforms" / "discord" / "reply_policy.py").is_file()
    assert capabilities.probe().ambient_silence is shipped_silence
    shutil.rmtree(store / "platforms" / "discord")                             # gone from where Hermes looks
    assert capabilities.probe().ambient_silence is False


def test_hermes_speech_providers_are_reviewed_and_count_only_where_the_running_hermes_ships_them(hermes):
    """The providers ``stt.provider``/``tts.provider`` may name are exactly the tested Hermes' built-in ones, without
    a command: each one is on the plugin's reviewed list (a provider a newer Hermes adds turns this red until it is
    reviewed), and a reviewed one this Hermes does not ship is refused here (Hermes 1.0.3 made ``gemini`` a built-in
    speech-to-text provider; on an older Hermes the name would be looked up as a command or a plugin)."""
    from dsp import hermes_api
    from dsp.managed import allowed, restricted

    try:
        from speech.transcription.settings import BUILTIN_STT_PROVIDERS
    except ImportError:
        from tools.transcription_common import BUILTIN_STT_PROVIDERS  # type: ignore[no-redef]
    try:
        from speech.command_provider import BUILTIN_TTS_PROVIDERS
    except ImportError:
        from tools.tts_tool import BUILTIN_TTS_PROVIDERS  # type: ignore[no-redef]

    stt, tts = frozenset(BUILTIN_STT_PROVIDERS) - {"local_command"}, frozenset(BUILTIN_TTS_PROVIDERS)
    assert stt <= allowed.STT_PROVIDERS, sorted(stt - allowed.STT_PROVIDERS)
    assert tts <= allowed.TTS_PROVIDERS, sorted(tts - allowed.TTS_PROVIDERS)
    assert hermes_api.builtin_speech_providers() == (frozenset(BUILTIN_STT_PROVIDERS), tts)
    context = restricted.context(None)
    for kind, own, reviewed in (("stt", stt, allowed.STT_PROVIDERS), ("tts", tts, allowed.TTS_PROVIDERS)):
        for name in sorted(reviewed | {"local_command", "someones_command"}):
            refused = {f.path for f in allowed.findings({kind: {"provider": name}}, context=context)
                       if f.kind == allowed.LOCKED}
            assert (f"{kind}.provider" not in refused) is (name in own), (kind, name)


def test_the_settings_page_suggests_only_what_the_operator_may_allow(hermes, tmp_path):
    """``member_profile_keys`` suggestions from the tested Hermes' own ``DEFAULT_CONFIG``: every one is a path the
    allowlist does not classify (never locked, never set by the plugin, never a whole mixed block), and the
    deliberately unclassified keys come with their reason."""
    from hermes_cli.config import DEFAULT_CONFIG

    from dsp.managed import allowed
    from dsp.web import member_profiles

    body = member_profiles.key_suggestions(tmp_path)
    keys = {s["key"]: s for s in body["suggestions"]}
    assert body["hermes"] is True and body["note"] is None
    for key in keys:
        assert allowed.unlock_problem(key) is None and allowed.classify(key) == allowed.UNCLASSIFIED, key
    assert not {k for k in keys if "." not in k and _mixed(k)}, "a mixed block is offered key by key"
    assert set(allowed.UNCLASSIFIED_KNOWN) <= set(keys)
    assert all(keys[k]["why"] == allowed.UNCLASSIFIED_KNOWN[k] for k in allowed.UNCLASSIFIED_KNOWN)
    offered_gateway = {k for k in keys if k.startswith("gateway.")}
    assert offered_gateway and not offered_gateway & {"gateway.proxy_url", "gateway.strict", "gateway.platforms"}
    assert {k for k in DEFAULT_CONFIG if allowed.classify(k) == allowed.UNCLASSIFIED and not _mixed(k)} <= set(keys)
    assert {k for k in DEFAULT_CONFIG if allowed.classify(k) == allowed.UNCLASSIFIED and not _mixed(k)}


def _add(checkout: Path, name: str) -> None:
    """Add the keys and default values of the Hermes at ``checkout`` to the reviewed file and record ``name`` (its
    tag or commit) in its ``refs``. Run with that Hermes' interpreter, one checkout per run."""
    import os
    import sys
    import tempfile

    with tempfile.TemporaryDirectory(prefix="hermes-defaults-") as home:
        os.environ["HERMES_HOME"] = home                     # importing Hermes may create files in its home
        sys.path.insert(0, str(checkout))
        from hermes_cli.config import DEFAULT_CONFIG

    snapshot = json.loads(REVIEWED.read_text(encoding="utf-8")) if REVIEWED.is_file() else {"refs": [], "defaults": {}}
    for path, value in leaves(DEFAULT_CONFIG).items():
        values = snapshot["defaults"].setdefault(path, [])
        if _canon(value) not in {_canon(v) for v in values}:
            values.append(json.loads(_canon(value)))
    snapshot["refs"] = [r for r in snapshot["refs"] if r != name] + [name]
    lines = [f"  {json.dumps(path)}: {json.dumps(values, sort_keys=True)}"
             for path, values in sorted(snapshot["defaults"].items())]
    REVIEWED.write_text('{"refs": ' + json.dumps(snapshot["refs"]) + ',\n "defaults": {\n' + ",\n".join(lines)
                        + "\n}}\n", encoding="utf-8")
    print(f"{REVIEWED.name}: {len(lines)} keys, refs {', '.join(snapshot['refs'])}")


if __name__ == "__main__":
    import sys

    if len(sys.argv) != 3 or not sys.argv[2].strip():
        sys.exit("usage: <hermes checkout>/.venv/bin/python -I tests/contract/test_config_keys.py <hermes checkout> "
                 "<its tag or commit>")
    _add(Path(sys.argv[1]).resolve(), sys.argv[2].strip())
