"""The operator's additional settings for member profiles (``member_profile_keys``, 4.1.0 design §5).

Read like ``operators`` (``dsp.config``), taken by every reader of the member-profile check through one door
(``dsp.manage.check_member_profile``; the configuration manager through ``Desired.unlocked``). Each reader is
pinned here with "passes with the entry, fails without it"; a locked path stays a finding whatever the operator
lists. Hermes' reader and writer are stood in by ``tests/fakes/managed_world.py``.
"""

from __future__ import annotations

import argparse
import ast
import logging
from pathlib import Path

import pytest
from fakes.managed_world import World, member_profile_config

from dsp import cli, config, hermes_api, manage
from dsp.managed import allowed, effective
from dsp.policy import hooks
from dsp.store import ops
from dsp.ui import managed_view
from dsp.web import member_profiles, policy_view, routes, settings_io

OP, GUILD, BOT = "100000000000000001", "200000000000000001", "400000000000000001"
PLUGIN_DIR = Path(__file__).resolve().parents[2]
# A key the allowlist deliberately leaves to the operator, and a .env name it does not classify.
EXTRA = {"curator": {"enabled": True}}
ENV_LINE = "MY_PROVIDER_REGION=zq-region-7\n"


def _settings(world, keys=None):
    """The plugin's settings in the default profile's config.yaml (the rest of the file stays)."""
    document = world.read("default") if (world.root / "config.yaml").is_file() else {}
    settings = {"operators": [OP]}
    if keys is not None:
        settings["member_profile_keys"] = keys
    document.setdefault("plugins", {}).setdefault("entries", {})["ctx_discord_policy"] = {"settings": settings}
    world.write("default", document)
    hooks.checker.forget()


@pytest.fixture
def world(tmp_path, monkeypatch):
    w = World(root=tmp_path / "root")
    w.root.mkdir()
    _settings(w)
    home = w.make_profile("members", member_profile_config(**EXTRA))
    (home / ".env").write_text(ENV_LINE, encoding="utf-8")
    w.install(monkeypatch, hermes_api)
    monkeypatch.setattr(config, "_reader", None)
    monkeypatch.setattr(config, "_warned", set())
    monkeypatch.setattr(effective, "problems", lambda desired, admitted, root: [])
    manage.record_bot(BOT, w.root)
    store = manage.store(w.root)
    ops.activate(store, BOT, GUILD, by="cli")
    ops.set_profiles(store, BOT, GUILD, members="members", by="cli")
    ops.set_general_profile(store, BOT, "members", by="cli")
    return w


ALLOW_BOTH = "curator, env:MY_PROVIDER_REGION"


# ── reading the setting ──────────────────────────────────────────────────────────────────────────────

@pytest.mark.parametrize("raw, entries", [
    (None, ()), ("", ()), ([], ()),
    (["curator", "env:MY_PROVIDER_REGION"], ("curator", "env:MY_PROVIDER_REGION")),
    ("curator, env:MY_PROVIDER_REGION,", ("curator", "env:MY_PROVIDER_REGION")),
    ('["curator", "curator", " display.runtime_footer "]', ("curator", "display.runtime_footer")),
])
def test_the_setting_is_read_in_every_form_operators_is_read_in(world, raw, entries):
    assert config.key_list(None, raw).entries == entries
    assert config.key_list(None, raw).readable


@pytest.mark.parametrize("entry, why", [
    ("hooks", "is locked"), ("hooks.pre_tool_call", "is locked"), ("gateway.proxy_url", "is locked"),
    ("secrets", "is locked"), ("terminal.cwd", "set by the plugin"), ("platform_toolsets.discord", "set by the plugin"),
    ("a..b", "not a dotted key path"), ("*", "not a dotted key path"), ("env:", "not an environment variable"),
    ("env:GATEWAY_PROXY_URL", "is locked"), ("env:DISCORD_BOT_TOKEN", "is locked"), (12, "not a dotted key path"),
    ("env:TERMINAL_ENV", "only local"),
])
def test_an_entry_that_is_locked_set_by_the_plugin_or_no_path_counts_for_nothing_and_is_named(world, entry, why):
    result = config.key_list(None, [entry, "curator"])
    assert result.entries == ("curator",)
    assert len(result.ignored) == 1 and why in result.ignored[0][1], result.ignored


def test_a_name_hermes_files_under_messaging_counts_for_nothing(world, monkeypatch):
    monkeypatch.setattr(hermes_api, "env_classification", lambda: ({"TELEGRAM_BOT_TOKEN": "messaging"}, {}))
    result = config.key_list(None, ["env:TELEGRAM_BOT_TOKEN"])
    assert result.entries == () and "platform adapter" in result.ignored[0][1]


def test_each_ineffective_entry_is_warned_once(world, caplog):
    _settings(world, "hooks, curator")
    with caplog.at_level(logging.WARNING, logger="ctx_discord_policy"):
        for _ in range(3):
            assert config.member_profile_keys(world.root) == ("curator",)
    warnings = [r.getMessage() for r in caplog.records if "member_profile_keys" in r.getMessage()]
    assert len(warnings) == 1 and "'hooks'" in warnings[0] and "locked" in warnings[0]


@pytest.mark.parametrize("raw", [{"curator": True}, True, 1.5, "[not json"])
def test_a_value_of_no_known_form_allows_nothing(world, raw):
    result = config.key_list(None, raw)
    assert result.entries == () and not result.readable


def test_a_setting_that_cannot_be_read_allows_nothing(world, monkeypatch):
    _settings(world, ALLOW_BOTH)

    def broken(home, key, default):
        raise RuntimeError("config.yaml is broken")

    monkeypatch.setattr(config, "_reader", broken)
    assert config.member_profile_key_list(world.root) == config.KeyList(readable=False)
    assert not manage.check_member_profile("members", world.root).ok


# ── every reader of the check takes the setting ─────────────────────────────────────────────────────

def _passes_only_with_the_setting(world, ok_now) -> None:
    """``ok_now()`` is False without the entries, True with them, and False again once they are gone."""
    _settings(world)
    assert ok_now() is False
    _settings(world, ALLOW_BOTH)
    assert ok_now() is True
    _settings(world, "curator")                 # the .env name alone still fails
    assert ok_now() is False


def test_the_door_takes_the_setting(world):
    _passes_only_with_the_setting(world, lambda: manage.check_member_profile("members", world.root).ok)
    found = manage.check_member_profile("members", world.root).findings
    assert [f.path for f in found] == ["env:MY_PROVIDER_REGION"] and found[0].unlockable


def test_the_runtime_hook_takes_the_setting(world):
    def ok_now():
        hooks.checker.forget()
        return hooks.member_profile_ok("members", world.root)

    _passes_only_with_the_setting(world, ok_now)


def test_the_configuration_manager_takes_the_setting(world):
    _settings(world, ALLOW_BOTH)
    manage.reconcile(BOT, root=world.root)          # the routes stand: a dry run then reports, never refuses

    def ok_now():
        return manage.reconcile(BOT, root=world.root, dry_run=True).checks["members"].ok

    _passes_only_with_the_setting(world, ok_now)
    _settings(world, ALLOW_BOTH)
    plan = manage.plan_for(manage.store(world.root).read(), BOT, root=world.root)
    assert plan.desired.unlocked == ("curator", "env:MY_PROVIDER_REGION")


def test_the_configuration_manager_refuses_a_route_into_a_profile_the_setting_does_not_cover(world):
    _settings(world)
    with pytest.raises(manage.Refused, match="curator"):
        manage.reconcile(BOT, root=world.root)
    _settings(world, ALLOW_BOTH)
    assert manage.reconcile(BOT, root=world.root).checks["members"].ok


def _cli(*argv: str) -> int:
    parser = argparse.ArgumentParser()
    cli.setup(parser)
    return cli.handler(parser.parse_args(list(argv)))


def test_the_cli_takes_the_setting(world, capsys):
    _passes_only_with_the_setting(world, lambda: _cli("check-profile", "members") == 0)
    _settings(world, ALLOW_BOTH)
    capsys.readouterr()
    assert _cli("status") == 0
    out = capsys.readouterr().out
    assert "member profile members: ok" in out and "curator, env:MY_PROVIDER_REGION" in out
    _settings(world)
    assert _cli("plan") == 1
    captured = capsys.readouterr()
    assert "curator.enabled is not on the list" in captured.out + captured.err


def test_status_names_the_entries_that_count_for_nothing(world, capsys):
    _settings(world, "curator, hooks, env:MY_PROVIDER_REGION, terminal.cwd")
    assert _cli("status") == 0
    out = capsys.readouterr().out
    assert "(member_profile_keys): curator, env:MY_PROVIDER_REGION" in out
    assert "no effect: hooks: hooks is locked" in out and "no effect: terminal.cwd: terminal.cwd is set by the plugin" in out


def test_policy_takes_the_setting(world):
    def ok_now():
        return "members" in managed_view.eligible(world.root).eligible

    _passes_only_with_the_setting(world, ok_now)


def test_the_settings_page_takes_the_setting(world):
    _passes_only_with_the_setting(world, lambda: policy_view.Probe().check_profile("members", world.root).ok)


def _member_turn_passes(world, monkeypatch) -> bool:
    """``pre_llm_call`` in the member profile for a member's ordinary turn (no server: no context is built)."""
    from dsp.instance import Instance

    env = {"HERMES_SESSION_PLATFORM": "discord", "HERMES_SESSION_ACTOR_ID": "100000000000000002"}
    monkeypatch.setattr(hermes_api, "session_env", lambda name: env.get(name, ""))
    monkeypatch.setattr(hermes_api, "hook_wait", lambda: None)        # no Hermes here to ask
    hooks.checker.forget()
    member = Instance(plugin_id="ctx_discord_policy", profile="members", home=world.home("members"), root=world.root)
    result = hooks.make_pre_llm_call(member)(platform="discord", user_message="hello")
    if result is not None and result.get("action") == "block":
        assert result["message"] == hooks.TURN_REFUSED
        return False
    return True


def test_the_member_turn_check_in_the_member_profile_takes_the_setting(world, monkeypatch):
    """``pre_llm_call`` in a member profile asks the same check (a turn that never passed the dispatch hook)."""
    _passes_only_with_the_setting(world, lambda: _member_turn_passes(world, monkeypatch))


# ── the configuration as Hermes loads it sees the same entries ──────────────────────────────────────

# What an administrator's managed overlay lays over the member profile, as Hermes would load it.
OVERLAY = {"mcp_servers": {"files": {"command": "npx"}}}


def _hermes_loads(monkeypatch, overlay) -> None:
    """Hermes is there (the check reads the configuration as Hermes loads it) and lays ``overlay`` over the member
    profile's file; its resolver and skill finder agree with the prepared profile, it would install no plugin
    there, and the administrator has no ``.env``."""
    monkeypatch.setattr(hermes_api, "hermes_available", lambda: True)
    monkeypatch.setattr(hermes_api, "left_core_installs", lambda home: [])
    monkeypatch.setattr(hermes_api, "managed_env_values", dict)
    monkeypatch.setattr(hermes_api, "default_config", dict)
    monkeypatch.setattr(hermes_api, "effective_discord_toolsets", lambda home, *a, **k: frozenset({"ctx_discord_policy"}))
    monkeypatch.setattr(hermes_api, "skill_names", lambda home: frozenset())
    monkeypatch.setattr(hermes_api, "effective_config", lambda config, distinct=True: {**config, **overlay})


READERS = {
    "door": lambda w, mp: manage.check_member_profile("members", w.root).ok,
    "runtime hook": lambda w, mp: (hooks.checker.forget(), hooks.member_profile_ok("members", w.root))[1],
    "member turn": _member_turn_passes,
    "configuration manager": lambda w, mp: manage.reconcile(BOT, root=w.root, dry_run=True).checks["members"].ok,
    "policy": lambda w, mp: "members" in managed_view.eligible(w.root).eligible,
    "settings page": lambda w, mp: policy_view.Probe().check_profile("members", w.root).ok,
    "cli": lambda w, mp: _cli("check-profile", "members") == 0,
}


@pytest.mark.parametrize("reader", sorted(READERS))
def test_every_reader_sees_the_configuration_as_hermes_loads_it_with_the_same_entries(world, monkeypatch, reader):
    """A key the overlay adds is a finding of the loaded view; the operator's entry that allows it in the file as
    written allows it there too, at every reader (the configuration manager's own check of a profile it prepares
    included)."""
    _settings(world, ALLOW_BOTH)
    manage.reconcile(BOT, root=world.root)          # the routes stand: a dry run then reports, never refuses
    _hermes_loads(monkeypatch, OVERLAY)
    _settings(world, ALLOW_BOTH)
    assert READERS[reader](world, monkeypatch) is False
    _settings(world, ALLOW_BOTH + ", mcp_servers")
    assert READERS[reader](world, monkeypatch) is True
    _settings(world, "mcp_servers, curator")        # the .env name alone still fails, in the loaded view too
    assert READERS[reader](world, monkeypatch) is False


def test_the_loaded_views_finding_is_named_as_such_and_the_operator_may_allow_it(world, monkeypatch):
    _settings(world, ALLOW_BOTH)
    manage.reconcile(BOT, root=world.root)
    _hermes_loads(monkeypatch, OVERLAY)
    _settings(world, ALLOW_BOTH)
    found = {f.path: f for f in manage.check_member_profile("members", world.root).findings}
    assert found["mcp_servers.files.command"].unlockable and "as Hermes loads it" in found["mcp_servers.files.command"].text
    checks = manage.reconcile(BOT, root=world.root, dry_run=True).checks["members"]
    assert {f.path for f in checks.findings} == set(found)                # the configuration manager sees the same


@pytest.mark.parametrize("reader", sorted(READERS))
def test_a_locked_key_in_the_loaded_view_stays_a_finding_whatever_the_operator_allows(world, monkeypatch, reader):
    _settings(world, ALLOW_BOTH)
    manage.reconcile(BOT, root=world.root)
    _hermes_loads(monkeypatch, {"gateway": {"strict": True, "trust_recent_files": False,
                                            "proxy_url": "https://elsewhere.example"}})
    _settings(world, ALLOW_BOTH + ", gateway, gateway.proxy_url")
    assert READERS[reader](world, monkeypatch) is False
    found = {f.path: f.kind for f in manage.check_member_profile("members", world.root).findings}
    assert found == {"gateway.proxy_url": allowed.LOCKED}, found


# ── locked stays locked ─────────────────────────────────────────────────────────────────────────────

def test_a_locked_path_stays_a_finding_whatever_prefix_the_operator_allows(world):
    world.make_profile("wide", member_profile_config(**EXTRA, gateway={
        "strict": True, "trust_recent_files": False, "bot_loop_guard": True, "proxy_url": "https://elsewhere.example"},
        hooks={"pre_tool_call": [{"command": "true"}]}))
    _settings(world, "curator, gateway, hooks, hooks.pre_tool_call")
    result = manage.check_member_profile("wide", world.root)
    paths = {f.path: f.kind for f in result.findings}
    assert paths == {"gateway.proxy_url": allowed.LOCKED, "hooks.pre_tool_call": allowed.LOCKED}, paths
    assert "gateway.bot_loop_guard" not in paths            # the prefix covers what is not classified
    _settings(world, "curator, gateway, hooks, hooks.pre_tool_call, gateway.proxy_url")
    assert {f.path for f in manage.check_member_profile("wide", world.root).findings} == set(paths)


def test_a_required_value_cannot_be_allowed_away(world):
    world.make_profile("loose", member_profile_config(terminal={"cwd": "/"}, memory={"memory_enabled": True}))
    _settings(world, "terminal, terminal.cwd, memory, memory.memory_enabled")
    kinds = {f.path: f.kind for f in manage.check_member_profile("loose", world.root).findings}
    assert kinds == {"terminal.cwd": allowed.REQUIRED, "memory.memory_enabled": allowed.REQUIRED,
                     "memory.user_profile_enabled": allowed.REQUIRED}, kinds


# ── no reader can forget the setting ────────────────────────────────────────────────────────────────

CHECKS = {"check", "check_profile", "check_config", "check_with_config", "env_check", "effective_findings",
          "findings", "env_findings"}
# Parts of the check that take no operator's entries because nothing they report can be allowed: called inside
# allowed.py and restricted.py only, never as a check of their own.
PARTS = {"env_ref_findings"}


def _calls(path: Path):
    """``(innermost function, called name, call)`` of every call of the member-profile check in ``path``."""
    found = []

    def visit(node, fn):
        for child in ast.iter_child_nodes(node):
            inner = child.name if isinstance(child, (ast.FunctionDef, ast.AsyncFunctionDef)) else fn
            if isinstance(child, ast.Call):
                func = child.func
                if isinstance(func, ast.Attribute) and isinstance(func.value, ast.Name) \
                        and func.value.id in ("restricted", "allowed") and func.attr in CHECKS | PARTS:
                    found.append((fn, f"{func.value.id}.{func.attr}", child))
                elif isinstance(func, ast.Name) and func.id in (CHECKS | PARTS) - {"check", "findings"}:
                    found.append((fn, func.id, child))
            visit(child, inner)

    visit(ast.parse(path.read_text(encoding="utf-8")), "<module>")
    return found


def test_every_check_outside_the_allowlist_names_the_operators_entries():
    """A new reader of the member-profile check that forgets the operator's ``member_profile_keys`` fails here.
    Outside ``restricted.py`` and ``allowed.py`` every call names ``unlocked``, the view of the configuration as
    Hermes loads it (``effective_findings``) included; ``restricted.check`` itself is called by the door
    (``manage.check_member_profile``) and the configuration manager (``Desired.unlocked``) through the one function of
    ``managed/examine.py`` only, and the check of a configuration in memory (``check_with_config``) there only; a part of
    the check that takes no entries (``env_ref_findings``) nowhere outside the two modules."""
    offenders, doors = [], []
    for path in sorted((PLUGIN_DIR / "dsp").rglob("*.py")):
        rel = path.relative_to(PLUGIN_DIR / "dsp").as_posix()
        if rel in ("managed/restricted.py", "managed/allowed.py"):
            continue
        for fn, name, call in _calls(path):
            keywords = {k.arg: k.value for k in call.keywords}
            where = f"{rel}:{call.lineno} {fn}: {name}"
            if name.split(".")[-1] in PARTS:
                offenders.append(where + ": a part of the check, not a check")
                continue
            if "unlocked" not in keywords:
                offenders.append(where + " without unlocked=")
                continue
            value = keywords["unlocked"]
            if isinstance(value, ast.Tuple) and not value.elts:
                offenders.append(where + " with unlocked=()")
            if name in ("restricted.check", "check_profile", "restricted.check_with_config", "check_with_config"):
                doors.append((rel, fn, name.split(".")[-1]))
    assert not offenders, offenders
    assert sorted(set(doors)) == [("managed/examine.py", "_examine", "check"),
                                  ("managed/examine.py", "prepared", "check_with_config")], doors
    # whoever asks that function names the entries as well
    for path in sorted((PLUGIN_DIR / "dsp").rglob("*.py")):
        for node in ast.walk(ast.parse(path.read_text(encoding="utf-8"))):
            if isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute) and node.func.attr == "question" \
                    and isinstance(node.func.value, ast.Name) and node.func.value.id == "checker":
                assert len(node.args) == 3 and "unlocked" in ast.unparse(node.args[2]), ast.unparse(node)


def test_inside_the_two_modules_every_part_of_the_check_passes_the_entries_on():
    """``restricted.py`` composes the check: each call of a part that takes the operator's entries passes them on
    (``unlocked=unlocked``), so the file as written, the configuration as Hermes loads it and the .env see the same
    entries; ``allowed.env_ref_findings`` reports only what no entry can allow."""
    path = PLUGIN_DIR / "dsp" / "managed" / "restricted.py"
    missing = []
    for fn, name, call in _calls(path):
        if name.split(".")[-1] in PARTS:
            continue
        value = {k.arg: k.value for k in call.keywords}.get("unlocked")
        if not (isinstance(value, ast.Name) and value.id == "unlocked") and fn != "_carried":
            missing.append(f"restricted.py:{call.lineno} {fn}: {name}")
    assert not missing, missing
    found = allowed.env_ref_findings({"agent": {"system_prompt": "${A}"}, "curator": {"x": "${B}"},
                                      "model": {"api_key": "${C}"}})
    assert [f.path for f in found] == ["agent.system_prompt", "curator.x"]
    assert all(not f.unlockable for f in found)


# ── the settings page ───────────────────────────────────────────────────────────────────────────────

class Settings(settings_io.HermesSettings):
    """The real reader of the default profile's settings over the world, a recording writer."""

    def __init__(self, world) -> None:
        self.world = world
        self.writes: list = []

    def write_settings(self, values):
        data = self.world.read("default")
        node = data["plugins"]["entries"]["ctx_discord_policy"]["settings"]
        changed = sorted(k for k, v in values.items() if node.get(k) != v)
        node.update(values)
        self.world.write("default", data)
        self.writes.append(dict(values))
        return changed

    def settings_changed(self, written):
        pass


def _page(world, method, path, body=None):
    req = routes.WebRequest(method=method, path=path, body=body, root=world.root, backend=Settings(world))
    return routes.handle(req)


def test_the_page_shows_the_entries_and_which_ones_count_for_nothing(world):
    _settings(world, "curator, hooks")
    got = _page(world, "GET", "/settings").body
    assert got["values"]["member_profile_keys"] == ["curator", "hooks"]
    assert got["ineffective"] == {"member_profile_keys": [{"entry": "hooks", "why": got["ineffective"][
        "member_profile_keys"][0]["why"]}]}
    assert "hooks is locked" in got["ineffective"]["member_profile_keys"][0]["why"]
    assert any(k["key"] == "member_profile_keys" for k in got["keys"])


@pytest.mark.parametrize("entry, reason", [("hooks", "hooks is locked"), ("gateway.proxy_url", "is locked"),
                                           ("terminal.cwd", "set by the plugin"), ("a..b", "not a dotted key path"),
                                           ("env:GATEWAY_PROXY_URL", "is locked")])
def test_the_page_refuses_to_save_an_entry_that_cannot_be_allowed_with_the_reason(world, entry, reason):
    got = _page(world, "GET", "/settings").body
    response = _page(world, "PUT", "/settings", {"expected_digest": got["digest"],
                                                 "values": {"member_profile_keys": ["curator", entry]}})
    assert response.status == 422 and response.body["error"]["field"] == "member_profile_keys"
    assert reason in response.body["error"]["message"] and entry in response.body["error"]["message"]
    assert "member_profile_keys" not in world.read("default")["plugins"]["entries"]["ctx_discord_policy"]["settings"]


@pytest.mark.parametrize("values", [
    ["curator"], [" curator ", "env:MY_PROVIDER_REGION"], ["cron, hooks"], ["curator", "cron,hooks"], ["[1]"],
    ["[curator]", "curator"], ["curator", "[x]"], ['["curator"]'], ["curator.enabled", "env:MY_PROVIDER_REGION"],
])
def test_what_the_page_accepts_is_read_back_as_exactly_the_entries_it_checked(world, values):
    """The page checks the entries it is sent and stores them as text; every reader splits that text
    (``config.list_entries``). Whatever the page accepts, ``member_profile_keys`` reads as exactly those entries:
    an entry the text would split (a comma) or turn into JSON (a leading ``[``) is refused with the reason."""
    got = _page(world, "GET", "/settings").body
    response = _page(world, "PUT", "/settings", {"expected_digest": got["digest"],
                                                 "values": {"member_profile_keys": values}})
    stored = world.read("default")["plugins"]["entries"]["ctx_discord_policy"]["settings"]
    entries = [v.strip() for v in values]
    if response.status == 200:
        assert list(config.member_profile_key_list(world.root).entries) == entries
        assert response.body["values"]["member_profile_keys"] == entries
        assert config.list_entries(stored["member_profile_keys"])[0] == entries
    else:
        bad = next(v for v in entries if "," in v or v.startswith("["))
        assert response.status == 422 and response.body["error"]["field"] == "member_profile_keys", response.body
        assert bad in response.body["error"]["message"]
        assert ("comma" if "," in bad else "starts with [") in response.body["error"]["message"]
        assert "member_profile_keys" not in stored
    assert response.status == (422 if any("," in v or v.startswith("[") for v in entries) else 200)


def test_the_page_saves_the_entries_as_text_and_the_check_follows(world):
    hooks.checker.forget()
    assert not hooks.member_profile_ok("members", world.root)
    got = _page(world, "GET", "/settings").body
    response = _page(world, "PUT", "/settings", {"expected_digest": got["digest"],
                                                 "values": {"member_profile_keys": ["curator", " env:MY_PROVIDER_REGION ",
                                                                                    "curator"]}})
    assert response.status == 200, response.body
    stored = world.read("default")["plugins"]["entries"]["ctx_discord_policy"]["settings"]
    assert stored["member_profile_keys"] == "curator, env:MY_PROVIDER_REGION"
    assert response.body["values"]["member_profile_keys"] == ["curator", "env:MY_PROVIDER_REGION"]
    hooks.checker.forget()
    assert hooks.member_profile_ok("members", world.root)


# ── suggestions ─────────────────────────────────────────────────────────────────────────────────────

def test_suggestions_without_hermes_offer_the_known_keys_and_what_member_profiles_carry_first(world):
    body = _page(world, "GET", "/member-profile-keys").body
    assert body["hermes"] is False and "can be typed" in body["note"]
    keys = [s["key"] for s in body["suggestions"]]
    assert keys[:2] == ["curator", "env:MY_PROVIDER_REGION"], keys
    first = body["suggestions"][0]
    assert first["carried_by"] == ["members"] and first["why"] == allowed.UNCLASSIFIED_KNOWN["curator"]
    assert body["suggestions"][1] == {"key": "env:MY_PROVIDER_REGION", "kind": "env", "why": "",
                                      "carried_by": ["members"]}
    assert set(allowed.UNCLASSIFIED_KNOWN) <= set(keys)
    assert "zq-region-7" not in str(body)                                # names, never values


def test_what_the_page_says_a_member_profile_carries_is_exactly_what_entries_open(world, monkeypatch):
    """Offered as carried: the findings an entry opens, in the file as written, as Hermes loads it (an overlay) and
    in the .env, each as an entry that opens it (a block classified key by key is never offered whole). Never a
    locked key, a refused value, a ${...} reference under a key nobody classified, or what the home adds: allowing
    every carried entry leaves exactly those."""
    _hermes_loads(monkeypatch, {"newblock": {"mode": "x"}})
    data = world.read("members")
    data["curator"] = {"note": "${MY_PROVIDER_REGION}"}                  # not classified, but a reference: locked
    data["context"] = {"engine": "elsewhere"}                            # a refused value
    data.setdefault("security", {})["website_blocklist"] = {"enabled": True, "rules_next": ["x"]}
    world.write("members", data)
    (world.home("members") / "gateway.json").write_text('{"platforms": {"telegram": {"enabled": true}}}',
                                                        encoding="utf-8")
    (world.home("members") / "hooks").mkdir()
    (world.home("members") / "hooks" / "handler.py").write_text("x = 1\n", encoding="utf-8")
    hooks.checker.forget()
    suggestions = member_profiles.key_suggestions(world.root)["suggestions"]
    carried = {s["key"] for s in suggestions if s["carried_by"]}
    assert carried == {"newblock.mode", "security.website_blocklist.rules_next", "env:MY_PROVIDER_REGION"}, carried
    assert not {s["key"] for s in suggestions} & {"curator.note", "context", "context.engine",
                                                   "security.website_blocklist"}
    _settings(world, ", ".join(sorted(carried)))
    result = manage.check_member_profile("members", world.root)
    assert not [f.path for f in result.findings if f.unlockable], result.problems
    assert {f.path: f.kind for f in result.findings} == {"curator.note": allowed.LOCKED,
                                                         "context.engine": allowed.LOCKED}
    assert any("gateway.json holds settings" in p for p in result.problems)
    assert any("gateway hook handlers" in p for p in result.problems)
    _settings(world, ", ".join(sorted(carried | {"curator"})))         # an entry does not open the reference
    assert {f.path: f.kind for f in manage.check_member_profile("members", world.root).findings}["curator.note"] \
        == allowed.LOCKED


def test_a_reference_under_a_key_nobody_classified_is_reported_as_locked(world):
    found = allowed.findings({"curator": {"note": "${X}", "enabled": True}})
    kinds = {f.path: f.kind for f in found}
    assert kinds["curator.note"] == allowed.LOCKED and kinds["curator.enabled"] == allowed.UNCLASSIFIED
    opened = {f.path: f.kind for f in allowed.findings({"curator": {"note": "${X}"}}, unlocked=["curator"])
              if f.kind != allowed.REQUIRED}
    assert opened == {"curator.note": allowed.LOCKED}


def test_suggestions_from_hermes_defaults_never_offer_a_locked_or_required_path_or_a_mixed_block(world, monkeypatch):
    monkeypatch.setattr(hermes_api, "default_config_paths", lambda: [
        "hooks", "hooks.pre_tool_call", "gateway", "gateway.proxy_url", "gateway.bot_loop_guard", "gateway.strict",
        "terminal", "terminal.cwd", "terminal.newer_key", "newblock", "newblock.mode", "secrets", "model", "model.default"])
    body = member_profiles.key_suggestions(world.root)
    keys = {s["key"] for s in body["suggestions"]}
    assert body["hermes"] is True and body["note"] is None
    assert {"gateway.bot_loop_guard", "terminal.newer_key", "newblock", "newblock.mode"} <= keys
    assert not keys & {"hooks", "hooks.pre_tool_call", "gateway", "gateway.proxy_url", "gateway.strict", "terminal",
                       "terminal.cwd", "secrets", "model", "model.default"}, keys
    for key in keys:
        assert allowed.unlock_problem(key) is None, key


def test_the_page_offers_no_entry_for_a_key_no_entry_can_name(world):
    """A key with a dot in its name (``approvals: {"a.b": 1}``) read as the nested path ``approvals.a.b``: the page offered
    that entry, and saving it opened nothing (the review bot on PR #787). Only what an entry can open is offered. Red on
    4.2.6."""
    config_ = world.read("members")
    config_["approvals"] = {"a.b": 1, "c": 1}
    world.write("members", config_)
    offered = {s["key"] for s in member_profiles.key_suggestions(world.root)["suggestions"] if s["carried_by"]}
    assert "approvals.c" in offered and not {k for k in offered if "a" in k.split(".") or '"' in k}, offered


def test_the_page_offers_an_address_of_a_speech_provider_with_its_reason(world):
    """#672, point 2: what the list leaves to the operator is offered as it is named, with why."""
    config_ = world.read("members")
    config_["stt"] = {"openai": {"base_url": "http://127.0.0.1:9000/v1", "model": "m"}}
    world.write("members", config_)
    rows = {s["key"]: s for s in member_profiles.key_suggestions(world.root)["suggestions"]}
    assert rows["stt.openai.base_url"]["carried_by"] == ["members"] and "audio" in rows["stt.openai.base_url"]["why"]
    assert "stt.openai" not in rows and "stt.openai.model" not in rows
    assert not manage.check_member_profile("members", world.root).ok
    _settings(world, ALLOW_BOTH + ", stt.openai.base_url")
    assert manage.check_member_profile("members", world.root).ok
