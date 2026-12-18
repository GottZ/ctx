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
