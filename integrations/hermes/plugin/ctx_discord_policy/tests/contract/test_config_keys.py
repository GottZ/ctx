"""Every key the tested Hermes knows is classified by the member-profile allowlist (``dsp/managed/allowed.py``).

``DEFAULT_CONFIG`` of the Hermes under test: each top-level key, and each key of a block the allowlist reads key by
key, at any depth (``agent``, ``gateway``, ``stt.openai``, ``voice.grok_live``, ...), is required, allowed, locked, or
deliberately not classified (``UNCLASSIFIED_KNOWN``). A key a newer Hermes adds turns this test red: the daily upstream run reports it as a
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
    (``model: <name>``, an exact rule), which says nothing about a key Hermes adds below it. The same for a block below
    it whose rule covers only the block itself (``stt.openai``, ``voice.grok_live``: until 4.2.7 two levels were read,
    and a key added to such a block was covered by the block, #672 point 3)."""
    from dsp.managed import allowed

    rules = allowed.rules_for()

    def below(path: tuple[str, ...], block: Mapping[str, Any]) -> list[str]:
        out = []
        for sub, value in block.items():
            node = path + (str(sub),)
            if isinstance(value, dict) and value and rules.read_key_by_key(node, rules.best(node)):
                out += below(node, value)
            elif not _covered(".".join(node)):
                out.append(".".join(node))
        return out

    missing = []
    for key, value in defaults.items():
        if _mixed(key) and isinstance(value, dict):
            missing += below((str(key),), value)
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


def _nodes(config: Mapping[str, Any], prefix: tuple[str, ...] = ()):
    """Every mapping of ``config`` that holds something, the whole one first, with its path."""
    yield prefix, config
    for key, value in config.items():
        if isinstance(value, dict) and value:
            yield from _nodes(value, prefix + (str(key),))


def test_a_key_hermes_adds_to_any_block_at_any_depth_is_reported(hermes):
    """#672, point 3: a key put into every block of the tested Hermes' ``DEFAULT_CONFIG``, one at a time and at every
    depth. The comparison with the reviewed defaults names each one, also inside a block the allowlist admits as a whole
    (``compression``, ``auxiliary.vision``); the classification names each one in a block it reads key by key. Red on
    4.2.6 for the second: a key added to ``stt.openai``, ``tts.gemini`` or ``voice.grok_live`` was covered by the block."""
    import copy

    from hermes_cli.config import DEFAULT_CONFIG

    from dsp.managed import allowed

    snapshot = json.loads(REVIEWED.read_text(encoding="utf-8"))["defaults"]
    rules = allowed.rules_for()
    known_drift, known_missing = set(drift(DEFAULT_CONFIG, snapshot)), set(unclassified_defaults(DEFAULT_CONFIG))
    unseen, unclassified, blocks, by_key = [], [], 0, 0
    for path, _node in list(_nodes(DEFAULT_CONFIG)):
        widened = copy.deepcopy(DEFAULT_CONFIG)
        node = widened
        for key in path:
            node = node[key]
        node["brand_new_knob"] = "x"
        name = ".".join(path + ("brand_new_knob",))
        blocks += 1
        if set(drift(widened, snapshot)) - known_drift != {f'{name} (new: "x")'}:
            unseen.append(name)
        if not path or rules.read_key_by_key(path, rules.best(path)):
            by_key += 1
            if set(unclassified_defaults(widened)) - known_missing != {name}:
                unclassified.append(name)
    hermes.write_report("added-keys", {"blocks": blocks, "read_key_by_key": by_key})
    assert blocks > 100 and by_key > 30, (blocks, by_key)                      # the walk reaches the blocks
    assert not unseen, unseen
    assert not unclassified, unclassified


EMPTIES = (None, "", [], {})


def test_an_empty_value_passes_only_where_hermes_own_merge_loses_nothing_by_it_or_a_rule_reads_the_key(hermes):
    """What Hermes makes of an empty value is its own merge of a profile's file over its defaults
    (``hermes_cli.config._deep_merge``), asked here for every key of the tested Hermes' ``DEFAULT_CONFIG`` that no rule
    reads, at any depth, and for a key it does not have in each block read key by key: an empty value that takes the
    place of a default that is set is a finding there, and every value but null and ``{}`` is one at the block itself.
    Red on 4.2.6: an empty value was a finding in approvals, privacy and webapp only."""
    from hermes_cli.config import DEFAULT_CONFIG, _deep_merge

    from dsp.managed import allowed, restricted

    context = restricted.context(None)
    rules = allowed.rules_for(context.platforms)

    def at(path, value) -> dict:
        out: dict[str, Any] = {}
        node = out
        for key in path[:-1]:
            node = node.setdefault(key, {})
        node[path[-1]] = value
        return out

    def named(path, value) -> bool:
        return any(f.path == ".".join(path) for f in allowed.findings(at(path, value), context=context))

    wrong, asked, blocks = [], 0, 0
    for path, node in _nodes(DEFAULT_CONFIG):
        if path and rules.read_key_by_key(path, rules.best(path)):
            blocks += 1
            wrong += [(".".join(path), value) for value in EMPTIES
                      if named(path, value) is not (_deep_merge(DEFAULT_CONFIG, at(path, value)) != DEFAULT_CONFIG)]
            wrong += [(".".join(path + ("brand_new_knob",)), value) for value in EMPTIES
                      if not named(path + ("brand_new_knob",), value)]
        for key, default in node.items():
            below = path + (str(key),)
            if rules.best(below) is not None or below in allowed.REQUIRED_VALUES or rules.read_key_by_key(below, None):
                continue
            for value in EMPTIES:
                asked += 1
                loses = _deep_merge(DEFAULT_CONFIG, at(below, value)) != DEFAULT_CONFIG and default not in EMPTIES
                if named(below, value) is not loses:
                    wrong.append((".".join(below), value))
    hermes.write_report("empty-values", {"asked": asked, "blocks": blocks})
    assert asked > 100 and blocks > 20, (asked, blocks)
    assert not wrong, wrong


def test_a_text_that_is_a_finding_is_one_as_the_key_of_a_mapping_too(hermes):
    """Every key of the tested Hermes that holds one value or none, and every key left to the operator, asked with a text and
    with mappings whose key is that text and which hold nothing else, at any depth: where the text is a finding, each of the
    mappings is. Not asked: where Hermes' default is a block of settings, and a mapping of names the allowlist reads as a
    block (``providers``, ``hooks``, ``secrets.onepassword.env``). Red at the first commit of 4.2.23, and on 4.2.22 for
    every key left to the operator that it knew."""
    from hermes_cli.config import DEFAULT_CONFIG

    from dsp.managed import allowed, restricted

    context = restricted.context(None)
    rules = allowed.rules_for(context.platforms)
    text = "Speak of it."

    def found(path, value) -> bool:
        for key in reversed(path):
            value = {key: value}
        return any(f.keys[:len(path)] == path and f.kind != allowed.REQUIRED
                   for f in allowed.findings(value, context=context))

    single = {path + (str(key),): value for path, node in _nodes(DEFAULT_CONFIG) for key, value in node.items()}
    blocks = {path for path, value in single.items() if isinstance(value, dict) and value}
    asked, passed = 0, []
    for path in sorted((set(single) | {allowed.split(key) for key in allowed.UNCLASSIFIED_KNOWN}) - blocks):
        rule = rules.best(path)
        if path in allowed.REQUIRED_VALUES or rules.read_key_by_key(path, rule) or not found(path, text) \
                or (rule is not None and rule.reads_block_at(path)):
            continue
        asked += 1
        passed += [(".".join(path), value) for value in ({text: ""}, {text: None}, {text: []}, {text: {}}, {"a": {text: ""}},
                                                         {"a": {"b": {text: []}}}) if not found(path, value)]
    hermes.write_report("texts-as-keys", {"asked": asked})
    assert asked > 100, asked
    assert not passed, passed


def test_a_reference_passes_wherever_hermes_reads_a_providers_entry(hermes):
    """The check lets ``${...}`` stand as a provider's key and address only at the places of ``allowed.PROVIDER_ENTRIES``.
    Hermes' own list of the blocks that hold such a reference (``config_secret_refs._credential_blocks``) is asked for every
    top-level key of its defaults and those of its older route sections, as a block, a map of blocks and a list; and every key
    of its ``DEFAULT_CONFIG`` with one of the two names is. One it adds turns this red."""
    from hermes_cli.config import DEFAULT_CONFIG
    from hermes_cli.config_secret_refs import _credential_blocks

    from dsp.managed import allowed

    def refused(config) -> list[str]:
        return [f.path for f in allowed.env_ref_findings(config, DEFAULT_CONFIG)]

    read, wrong = 0, []
    for head in sorted({*DEFAULT_CONFIG, "custom_providers", "fallback_providers", "fallback_model", "model_aliases"}):
        block = {"api_key": "${KEY}", "base_url": "${URL}"}
        for config in ({head: block}, {head: {"corp": block}}, {head: [block]}):
            if any(found is block for found in _credential_blocks(config)):
                read += 1
                wrong += refused(config)
    named = [path for path in leaves(DEFAULT_CONFIG) if path.rpartition(".")[2] in allowed.ENV_REF_FIELDS]
    for path in named:
        config: Any = "${X}"
        for key in reversed(path.split(".")):
            config = {key: config}
        wrong += refused(config)
    hermes.write_report("provider-entries", {"read": read, "named": named})
    assert read >= 7 and len(named) >= 20, (read, named)
    assert not wrong, wrong


def test_a_reference_is_refused_where_hermes_own_list_reads_no_entry(hermes):
    """The other side, for the sections of that list: a block, a map of blocks and a list, each with names a setting has too. The
    check lets the reference stand in exactly those the list reads: a map of blocks is no list of entries
    (``fallback_model``), and a list no map of them (``auxiliary``). Red on 4.2.23 for both."""
    from hermes_cli.config import DEFAULT_CONFIG
    from hermes_cli.config_secret_refs import _credential_blocks

    from dsp.managed import allowed

    differs, passed = [], 0
    for head in ("model", "delegation", "auxiliary", "providers", "custom_providers", "fallback_providers", "fallback_model"):
        block = {"api_key": "${KEY}", "base_url": "${URL}"}
        for held in (block, [block], [[block]], *({name: block} for name in ("corp", "0", "model", "provider")), {"corp": [block]}):
            read = any(found is block for found in _credential_blocks({head: held}))
            refused = [f.path for f in allowed.env_ref_findings({head: held}, DEFAULT_CONFIG)]
            passed += read
            if len(refused) != (0 if read else 2):
                differs.append((head, held, read, refused))
    assert passed == 16, passed
    assert not differs, differs


def test_every_setting_hermes_reads_beside_the_entries_of_a_section_is_in_the_table(hermes):
    """``image_gen.<provider>`` is a provider's entry and ``image_gen.model`` a setting beside them;
    ``allowed.BESIDE_THE_ENTRIES`` names those settings. Asked for each section there: the keys of Hermes'
    ``DEFAULT_CONFIG`` that hold no block, its own list of the keys that select a backend, and for ``image_gen`` and
    ``video_gen``, which have no defaults, every text its modules ask the section for (read from their syntax tree) that is no
    provider's name. A new one turns this red until it is looked at."""
    import ast
    import re

    from hermes_cli.config import DEFAULT_CONFIG
    from tools.tool_backend_helpers import selection_config_keys

    from dsp.managed import allowed

    read: dict[str, set[str]] = {}
    for section in allowed.BESIDE_THE_ENTRIES:
        node: Any = DEFAULT_CONFIG
        for key in section:
            node = node.get(key) if isinstance(node, dict) else None
        single = {str(key) for key, value in node.items() if not isinstance(value, dict)} if isinstance(node, dict) else set()
        read[".".join(section)] = single | {allowed.split(key)[-1] for key in selection_config_keys()
                                            if allowed.split(key)[:-1] == section}
    providers = {}
    for section in ("image_gen", "video_gen"):
        providers[section] = {p.name for p in (hermes.src / "plugins" / section).iterdir() if p.is_dir()}
        whole = rf"(?:\bget|_section)\((?:\w+, )?'{section}'(?:, {{}})?\)|\bload_{section}_config\(\)"
        for file in (p for folder in ("agent", "hermes_cli", "plugins", "tools") for p in (hermes.src / folder).rglob("*.py")):
            text = file.read_text(encoding="utf-8")
            if section not in text:
                continue
            for function in ast.walk(ast.parse(text)):
                if isinstance(function, (ast.FunctionDef, ast.AsyncFunctionDef)):
                    code = ast.unparse(function)
                    held = "|".join({rf"\b{name}" for name in re.findall(rf"(\w+) = [^\n]*(?:{whole})(?! *\.)", code)} | {whole})
                    read[section] |= set(re.findall(rf"(?:{held})\.get\('([\w-]+)'", code))
                    read[section] |= set(re.findall(rf"\bcfg_get\(\w+(?:\(\))?, '{section}', '([\w-]+)'", code))
                    read[section] |= set(re.findall(rf"\b_read_{section}_key\('([\w-]+)'", code))
        read[section] -= providers[section] | {section}         # ``cfg = cfg.get("video_gen")``: the name holds both
    hermes.write_report("beside-the-entries", {"read": {k: sorted(v) for k, v in read.items()},
                                               "providers": {k: sorted(v) for k, v in providers.items()}})
    assert {"model", "provider", "max_parallel_requests"} <= read["image_gen"], read
    assert {"model", "provider"} <= read["video_gen"] and len(providers["image_gen"]) > 5 < 2 * len(providers["video_gen"]), read
    table = {".".join(section): keys for section, keys in allowed.BESIDE_THE_ENTRIES.items()}
    assert not {k: sorted(v - table[k]) for k, v in read.items() if v - table[k]}
    assert not {k: sorted(v & table[k]) for k, v in providers.items() if v & table[k]}


def test_every_key_hermes_reads_in_a_speech_providers_block_is_one_of_the_tables(hermes):
    """#672, point 2: Hermes reads keys of a provider's block it does not list in its ``DEFAULT_CONFIG``
    (``stt.openai.base_url``, ``tts.piper.voices_dir``), so no comparison of defaults names them. Its speech modules are
    read here (their syntax tree): every text a ``.get()`` or a helper of theirs asks a provider's block for is a key the
    allowlist allows for that provider, or one it leaves to the operator; where the name Hermes gives the block does not
    say whose it is, for some provider. A new one turns this red until it is looked at; the block is read key by key, so a
    profile that carries it meanwhile fails its check."""
    import ast

    from dsp.managed import allowed

    files = [p for folder in ("speech/transcription", "speech/synthesis") for p in (hermes.src / folder).glob("*.py")]
    files += [p for pattern in ("tts*.py", "transcription*.py") for p in (hermes.src / "tools").glob(pattern)]
    # the names Hermes' modules give a provider's block (the whole stt and tts section has others: stt_config, cfg, ...)
    sections = {"openai_config", "openai_cfg", "oai_config", "xai_config", "elevenlabs_config", "el_config",
                "gemini_config", "mi_config", "mm_config", "di_config", "edge_config", "kt_config", "neutts_config",
                "piper_config", "local_cfg", "prov_cfg", "self.section", "section"}
    # those that say whose block it is, for speech to text and for text to speech ("": either is not a block there)
    whose = {"openai_config": ("openai", ""), "oai_config": ("", "openai"), "xai_config": ("xai", "xai"),
             "elevenlabs_config": ("elevenlabs", ""), "el_config": ("", "elevenlabs"), "gemini_config": ("gemini", "gemini"),
             "mi_config": ("", "mistral"), "mm_config": ("", "minimax"), "di_config": ("", "deepinfra"),
             "edge_config": ("", "edge"), "kt_config": ("", "kittentts"), "neutts_config": ("", "neutts"),
             "piper_config": ("", "piper"), "local_cfg": ("local", "")}
    read: dict[str, set[str]] = {}
    misplaced = []
    for file in files:
        for node in ast.walk(ast.parse(file.read_text(encoding="utf-8"))):
            if not isinstance(node, ast.Call) or not node.args:
                continue
            if isinstance(node.func, ast.Attribute) and node.func.attr == "get":
                owner, key = ast.unparse(node.func.value), node.args[0]
            elif ast.unparse(node.func).endswith("_config_number") and len(node.args) > 1:
                owner, key = ast.unparse(node.args[0]), node.args[1]
            else:
                continue
            if owner in sections and isinstance(key, ast.Constant) and isinstance(key.value, str):
                read.setdefault(key.value, set()).add(f"{file.name}:{node.lineno}")
                stt = "transcription" in str(file.relative_to(hermes.src))
                name = whose.get(owner, ("", ""))[0 if stt else 1]
                path = f"{'stt' if stt else 'tts'}.{name}.{key.value}"
                if name and allowed.classify(path) != allowed.ALLOWED and path not in allowed.UNCLASSIFIED_KNOWN:
                    misplaced.append(f"{path} ({file.name}:{node.lineno})")
    allowed_keys = {k for keys in (*allowed._STT_KEYS.values(), *allowed._TTS_KEYS.values()) for k in keys.split()}
    left = {k.split(".", 2)[2] for k in allowed.UNCLASSIFIED_KNOWN if k.startswith(("stt.", "tts."))}
    hermes.write_report("speech-keys", {"read": sorted(read), "left_to_the_operator": sorted(left & set(read))})
    assert {"base_url", "voices_dir", "persona_prompt_file", "voice_id", "timeout"} <= set(read), sorted(read)
    # Hermes 0.23.2 to main also ask a cloud trim's settings of the whole stt section by the same helper
    unknown = {k: sorted(v) for k, v in read.items()
               if k not in allowed_keys | left | {"max_text_length", "cloud_trim_threshold_db", "cloud_trim_keep_ms"}}
    assert not unknown and not misplaced, (unknown, misplaced)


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
    from dsp.managed import allowed, restricted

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
    # what the check knows of this Hermes (Context.left_core, from its own rows), and a Hermes that cannot say
    contexts = (allowed.Context(workspace="/w", left_core=restricted.context(None).left_core), allowed.Context(workspace="/w"))
    assert contexts[0].left_core is not None

    def refused(config, path, context):
        return (path, allowed.LOCKED) in {(f.path, f.kind) for f in allowed.findings(config, context=context, unlocked=[path])}
    named = {name for name in candidates if allowed.left_core_toolset(name, contexts[0].left_core) is not None}
    hermes.write_report("left-core-toolsets", {"counted": sorted(counted), "tried": len(candidates), "refused": sorted(named)})
    assert counted <= named, sorted(counted - named)
    # no name of a platform is refused that Hermes does not count (allowed.LEFT_CORE_NOT_COUNTED): a new one turns this red
    assert named <= counted | set(allowed.LEFT_CORE_TOOLSETS), sorted(named - counted - set(allowed.LEFT_CORE_TOOLSETS))
    for name in sorted(counted):
        for context in contexts:
            assert refused({"toolsets": [name]}, "toolsets", context), name
            assert refused({"platform_toolsets": {"cli": [name]}}, "platform_toolsets.cli", context), name
    # The feature's own platform's row, which the allowlist lets through as Hermes does (_toolset_listed's
    # own_platform): if Hermes counts it as use, the allowlist must refuse it there too.
    for name in sorted(named | set(allowed.LEFT_CORE_TOOLSETS)):
        row = allowed.left_core_toolset(name, contexts[0].left_core)
        if not row:
            continue
        (home / "config.yaml").write_text(json.dumps({"platform_toolsets": {row: [name]}}), encoding="utf-8")
        counts = any(feature_in_use(feature, home, process_env=False) for feature in LEFT_CORE)
        found = allowed.findings({"platform_toolsets": {row: [name]}}, context=contexts[0])
        assert not counts or (f"platform_toolsets.{row}", allowed.LOCKED) in {(f.path, f.kind) for f in found}, \
            (name, row)


def test_the_plugin_reads_from_hermes_rows_which_platforms_its_core_does_not_have(hermes):
    """``hermes_api.left_core_platforms`` reads ``platform`` of every left-core row: there, and empty for a feature that is no
    platform. A row without the field, or with one of another name, a table without a row or a Hermes without the table turns
    this red; the check refuses the toolset of every platform then. Each platform the rows name is one Hermes' core ships no
    adapter of, and each platform an earlier Hermes shipped as a bundled plugin and a later one does not is in one of the
    two: shipped, or named by a row."""
    from dsp import hermes_api
    from dsp.managed import restricted
    from hermes_cli.left_core_migration import LEFT_CORE

    named = hermes_api.left_core_platforms()
    hermes.write_report("left-core-platforms", {"named": sorted(named) if named is not None else None})
    assert all(isinstance(row.platform, str) for row in LEFT_CORE)
    assert named == {row.platform for row in LEFT_CORE if row.platform} == restricted.context(None).left_core
    shipped, _aliases = hermes_api.bundled_platforms()
    assert shipped and not named & shipped, sorted(named & shipped)
    for platform in ("raft", "simplex", "sms", "irc"):
        assert (platform in named) is not (platform in shipped), platform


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


def test_a_catalog_platform_entry_is_a_default_for_the_check_only_where_hermes_reads_one(hermes, tmp_path):
    """The review bot's point 2 on PR #714 at 118a66f9: Hermes' loader makes an entry a default only for the boolean
    ``true`` or a version spec the running Hermes satisfies, in tier official or verified (``entry_from_mapping``:
    ``_default_here`` and the tier; 0.23.2 takes only ``true``). The check locks the ``.env`` names of every entry
    Hermes' loader makes a default, and beyond those only of an entry with a version spec in such a tier (Hermes
    judges the spec of the catalog it reads, live or cached, which the check does not read). Red before: every truthy
    ``default`` counted, in any tier."""
    from hermes_cli.plugin_catalog import load_catalog
    from hermes_yaml import safe_load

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
    written = {f"KEY_{n}_OFFICIAL" for n, d in enumerate(CATALOG_DEFAULTS)
               if (value := safe_load(f"d: {d}")["d"]) is True
               or (isinstance(value, str) and hermes_api.catalog_default_written(value))}
    hermes.write_report("catalog-defaults", {"hermes": sorted(hermes_defaults), "check": sorted(ours)})
    assert hermes_defaults <= ours, sorted(hermes_defaults - ours)             # never a default left unlocked
    assert ours == written, sorted(ours ^ written)                             # true or a spec, official tier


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
