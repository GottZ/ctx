"""Every key the tested Hermes knows is classified by the member-profile allowlist (``dsp/managed/allowed.py``).

``DEFAULT_CONFIG`` of the Hermes under test: each top-level key, and each key of a mixed block (one with rules
below it: ``agent``, ``gateway``, ``memory``, ...), is required, allowed, locked, or deliberately not classified
(``UNCLASSIFIED_KNOWN``). A key a newer Hermes adds turns this test red: the daily upstream run reports it as a
security finding (``ci/compat_report.py``), while member profiles that carry the key stay closed until someone
classifies it. Hermes' platform names must be in the allowlist's own list, which locks a bot of the profile's own.
"""

from __future__ import annotations

from typing import Any, Mapping


def _mixed(top: str) -> bool:
    from dsp.managed import allowed

    patterns = [r.pattern for r in allowed.RULES + allowed._platform_rules(allowed.PLATFORMS)]
    patterns += list(allowed.REQUIRED_VALUES)
    return any(len(p) > 1 and p[0] == top for p in patterns)


def _covered(path: str) -> bool:
    from dsp.managed import allowed

    return allowed.classify(path) != allowed.UNCLASSIFIED or allowed.is_known_unclassified(path)


def unclassified_defaults(defaults: Mapping[str, Any]) -> list[str]:
    """The keys of ``defaults`` the allowlist does not classify, sorted."""
    missing = []
    for key, value in defaults.items():
        if _covered(key):
            continue
        if _mixed(key) and isinstance(value, dict):
            missing += [f"{key}.{sub}" for sub in value if not _covered(f"{key}.{sub}")]
        elif not (_mixed(key) and value in (None, "", {}, [])):
            missing.append(key)
    return sorted(missing)


def test_every_key_of_hermes_defaults_is_classified(hermes):
    from hermes_cli.config import DEFAULT_CONFIG

    missing = unclassified_defaults(DEFAULT_CONFIG)
    hermes.write_report("config-keys", {"unclassified": missing, "top_level": len(DEFAULT_CONFIG)})
    assert not missing, ("keys of Hermes' DEFAULT_CONFIG the member-profile allowlist does not classify (add them to "
                         "dsp/managed/allowed.py): " + ", ".join(missing))


def test_red_a_new_key_is_reported():
    from hermes_cli.config import DEFAULT_CONFIG

    widened = {**DEFAULT_CONFIG, "brand_new_feature": {"command": "x"},
               "agent": {**DEFAULT_CONFIG["agent"], "brand_new_knob": 1}}
    assert unclassified_defaults(widened) == ["agent.brand_new_knob", "brand_new_feature"]


def test_every_platform_hermes_names_is_known_to_the_allowlist():
    from gateway.config import Platform

    from dsp.managed import allowed

    names = {str(p.value) for p in Platform}
    assert names <= allowed.PLATFORMS, sorted(names - allowed.PLATFORMS)
    assert all(allowed.classify(f"{name}.enabled") == allowed.LOCKED for name in names)


def test_hermes_speech_providers_are_the_allowlists():
    """The providers ``stt.provider``/``tts.provider`` may name are Hermes' built-in ones, without a command."""
    from dsp.managed import allowed

    try:
        from speech.transcription.settings import BUILTIN_STT_PROVIDERS
    except ImportError:
        from tools.transcription_common import BUILTIN_STT_PROVIDERS  # type: ignore[no-redef]
    try:
        from speech.command_provider import BUILTIN_TTS_PROVIDERS
    except ImportError:
        from tools.tts_tool import BUILTIN_TTS_PROVIDERS  # type: ignore[no-redef]

    assert allowed.STT_PROVIDERS == frozenset(BUILTIN_STT_PROVIDERS) - {"local_command"}
    assert allowed.TTS_PROVIDERS == frozenset(BUILTIN_TTS_PROVIDERS)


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
