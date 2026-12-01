"""The rights table of /policy (4.0), complete per role x setting, and role resolution.

The invariant of 4.0: every setting that changes Hermes' configuration is operator-only.
"""

from __future__ import annotations

import pytest

OP = "900000000000000011"
ADMIN = "900000000000000021"
OTHER = "900000000000000031"
ROLE_A = "900000000000000041"
ROLE_B = "900000000000000042"

O, M = "operator", "manager"

# Written out independently of the code: who may use what.
EXPECTED = {
    "panel.open": {O, M},
    "guild.activate": {O},
    "guild.pause": {O},                 # 3.x: managers too; 4.0: pausing changes Hermes' configuration
    "guild.unbind": {O},
    "guild.request": {M},
    "channels": {O},                    # 3.x: managers too; 4.0: free_response_channels / ignored_channels
    "member_role": {O},
    "profile": {O},
    "general_profile": {O},
    "config.apply": {O},
    "identity": {O, M},
    "wake_names": {O},                  # 4.0: written into Hermes' discord.mention_patterns where Hermes has them
    "guidance": {O, M},
    "public_lanes": {O},
    "operator_lane": {O},
    "managers": {O},
    "templates": {O},
    "operators": set(),
    "status.full": {O},
    "status.summary": {O, M},
}
CONFIG = {"guild.activate", "guild.pause", "guild.unbind", "channels", "member_role", "profile", "general_profile",
          "config.apply", "wake_names"}


@pytest.fixture
def perms(anchor):
    config = anchor.mod("config")
    settings = {"operators": [OP]}
    config.set_reader(lambda home, key, default: settings.get(key, default))
    module = anchor.mod("ui.perms")
    module.settings = settings
    yield module
    config.set_reader(None)


def actor(perms, role):
    return perms.Actor("900000000000000099", role)


def test_table_covers_exactly_the_designed_settings(perms):
    assert set(perms.SETTINGS) == set(EXPECTED)
    assert len(perms.TABLE) == len(perms.SETTINGS)


@pytest.mark.parametrize("key", sorted(EXPECTED))
@pytest.mark.parametrize("role", ["operator", "manager", "member"])
def test_matrix(perms, key, role):
    allowed = role in EXPECTED[key]
    assert perms.may(actor(perms, role), key) is allowed
    if allowed:
        perms.require(actor(perms, role), key)
    else:
        with pytest.raises(perms.Refused) as exc:
            perms.require(actor(perms, role), key)
        assert str(exc.value)  # every refusal says why


def test_every_setting_that_changes_hermes_configuration_is_operator_only(perms):
    assert perms.CONFIG_SETTINGS == CONFIG
    for key in CONFIG:
        assert perms.SETTINGS[key].roles == frozenset({O}), key
        for role in ("manager", "member", "host"):
            with pytest.raises(perms.Refused):
                perms.require_config(actor(perms, role), key)
        perms.require_config(actor(perms, "operator"), key)
    with pytest.raises(perms.Refused, match="not a configuration action"):
        perms.require_config(actor(perms, "operator"), "identity")


def test_config_paths_are_the_ones_hermes_configuration_carries(perms):
    paths = {f for key in CONFIG for f in perms.SETTINGS[key].fields}
    assert paths == {"conversation.ambient_channels", "conversation.excluded_channels", "admission.member_role",
                     "profiles.members", "profiles.operators", "profiles.set_by", "profiles.set_at",
                     "identity.wake_names"}


def test_every_schema_field_belongs_to_exactly_one_setting(perms, anchor):
    schema = anchor.mod("store.schema")
    for path in schema.field_paths():
        owners = perms.owners_of(path)
        if path in perms.BOOKKEEPING:
            assert owners == [], path
        else:
            assert len(owners) == 1, (path, owners)


def test_operator_only_settings_are_exactly_the_locked_rows(perms):
    locked = {k for k, roles in EXPECTED.items() if roles == {O}}
    assert locked == CONFIG | {"public_lanes", "operator_lane", "managers", "templates", "status.full"}
    for key in locked:
        assert not perms.may(actor(perms, "manager"), key)


def test_no_setting_writes_the_operator_list_or_authority(perms):
    written = {f for s in perms.TABLE for f in s.fields}
    assert not {f for f in written if "operator" in f and f not in ("operator_lane.channel_hydration",
                                                                       "prompts.guild_in_operator_lane",
                                                                       "profiles.operators")}
    assert perms.SETTINGS["operators"].roles == frozenset()


def test_state_transitions_need_the_matching_setting(perms):
    t = perms.TRANSITIONS
    assert t[("unbound", "pending")] == t[("pending", "active")] == "guild.activate"
    assert t[("active", "paused")] == t[("paused", "active")] == "guild.pause"
    assert t[("pending", "unbound")] == t[("active", "unbound")] == t[("paused", "unbound")] == "guild.unbind"
    manager = actor(perms, "manager")
    for pair in t:
        assert not perms.may(manager, perms.transition_setting(*pair)), pair
    assert perms.transition_setting("unbound", "active") is None             # activation is two steps
    assert perms.transition_setting("unbound", "paused") is None


def resolve(perms, home, user, *, manage=False, roles=(), guild=None):
    return perms.resolve(user_id=user, manage_guild=manage, role_ids=roles, owner_home=home, guild_config=guild)


def test_operator_comes_only_from_the_configuration(perms, anchor):
    home = anchor.home
    assert resolve(perms, home, OP).role == "operator"                     # even without Manage Server
    admin = resolve(perms, home, ADMIN, manage=True, roles=[ROLE_A])      # Administrator, "Operator" role …
    assert admin.role == "manager" and not admin.is_operator
    perms.settings["operators"] = [ADMIN]
    assert resolve(perms, home, ADMIN, manage=True).role == "operator"    # … until the config says so
    assert resolve(perms, home, OP).role == "member"                       # and removal applies at once


def test_reading_operators_failing_means_no_operator(perms, anchor):
    def broken(home, key, default):
        raise OSError("config unreadable")

    anchor.mod("config").set_reader(broken)
    assert resolve(perms, anchor.home, OP).role == "member"
    assert resolve(perms, anchor.home, OP, manage=True).role == "manager"


@pytest.mark.parametrize(("managers", "manage", "roles", "expected"), [
    (None, True, [], "manager"),
    ({"mode": "discord_admins", "role_ids": []}, True, [], "manager"),
    ({"mode": "discord_admins", "role_ids": []}, False, [], "member"),
    ({"mode": "role", "role_ids": [ROLE_A]}, True, [ROLE_A], "manager"),
    ({"mode": "role", "role_ids": [ROLE_A]}, True, [ROLE_B], "member"),
    ({"mode": "role", "role_ids": [ROLE_A]}, False, [ROLE_A], "member"),     # role without Manage Server
    ({"mode": "operators_only", "role_ids": []}, True, [], "member"),
    ({"mode": "something-new", "role_ids": []}, True, [], "member"),        # unknown mode fails closed
])
def test_manager_modes(perms, anchor, managers, manage, roles, expected):
    guild = None if managers is None else {"managers": managers}
    assert resolve(perms, anchor.home, ADMIN, manage=manage, roles=roles, guild=guild).role == expected


def test_member_refusals_name_the_reason_and_the_next_step(perms, anchor):
    plain = resolve(perms, anchor.home, OTHER)
    assert "Manage Server" in perms.refusal(plain, "panel.open") and "Next step" in perms.refusal(plain, "panel.open")
    role_mode = resolve(perms, anchor.home, ADMIN, manage=True, roles=[ROLE_B],
                        guild={"managers": {"mode": "role", "role_ids": [ROLE_A]}})
    assert f"<@&{ROLE_A}>" in perms.refusal(role_mode, "identity")
    closed = resolve(perms, anchor.home, ADMIN, manage=True, guild={"managers": {"mode": "operators_only"}})
    assert "only the bot's operator" in perms.refusal(closed, "identity")


def test_manager_refusals_point_to_the_operator(perms):
    manager = actor(perms, "manager")
    assert "Ask the operator to activate" in perms.refusal(manager, "guild.activate")
    for key in ("public_lanes", "managers", "templates", "guild.unbind", "guild.pause", "channels", "member_role",
                "profile"):
        text = perms.refusal(manager, key)
        assert "Only the bot's operator" in text and "Next step" in text
    for key in ("guild.pause", "channels", "member_role"):
        refusal = perms.refusal(manager, key)
        assert "Hermes'" in refusal and "configuration" in refusal
    assert "Hermes configuration" in perms.refusal(manager, "operators")
    assert "activate the policy directly" in perms.refusal(actor(perms, "operator"), "guild.request")


def test_wake_names_reach_hermes_configuration_so_only_operators_set_them(perms):
    """Wake names become Hermes' ``discord.mention_patterns`` at the next apply (where Hermes has the key): a
    server manager may not set them, through the identity form or otherwise."""
    manager = actor(perms, "manager")
    with pytest.raises(perms.Refused):
        perms.check_write(manager, "identity", ["identity.wake_names"])
    assert perms.owners_of("identity.wake_names") == ["wake_names"]
    assert not perms.may(manager, "wake_names") and perms.may(actor(perms, "operator"), "wake_names")


def test_check_write_refuses_paths_outside_the_setting(perms):
    manager = actor(perms, "manager")
    perms.check_write(manager, "identity", ["identity.bot_name"])
    with pytest.raises(perms.Refused):
        perms.check_write(manager, "identity", ["identity.bot_name", "conversation.ambient_channels"])
    with pytest.raises(perms.Refused):
        perms.check_write(manager, "channels", ["conversation.ambient_channels"])
    perms.check_write(actor(perms, "operator"), "channels", ["conversation.ambient_channels"])


def test_visible_settings_are_derived_from_the_table(perms):
    for role in ("operator", "manager", "member"):
        assert set(perms.visible(actor(perms, role))) == {k for k, r in EXPECTED.items() if role in r}


class _Perms:
    def __init__(self, manage_guild=False, administrator=False):
        self.manage_guild = manage_guild
        self.administrator = administrator


class _Role:
    def __init__(self, rid):
        self.id = int(rid)


class _User:
    def __init__(self, uid, roles=(), raw=()):
        self.id = int(uid)
        self.roles = [_Role(r) for r in roles]
        self._roles = [int(r) for r in raw]


class _Interaction:
    def __init__(self, user, perms):
        self.user = user
        self.permissions = perms


def test_from_interaction_reads_discord_permissions_and_roles(perms, anchor):
    home = anchor.home
    admin_flag = _Interaction(_User(ADMIN), _Perms(administrator=True))
    assert perms.from_interaction(admin_flag, owner_home=home, guild_config=None).role == "manager"
    none = _Interaction(_User(ADMIN), _Perms())
    assert perms.from_interaction(none, owner_home=home, guild_config=None).role == "member"
    guild = {"managers": {"mode": "role", "role_ids": [ROLE_A]}}
    cached = _Interaction(_User(ADMIN, roles=[ROLE_A]), _Perms(manage_guild=True))
    assert perms.from_interaction(cached, owner_home=home, guild_config=guild).role == "manager"
    uncached = _Interaction(_User(ADMIN, raw=[ROLE_A]), _Perms(manage_guild=True))
    assert perms.from_interaction(uncached, owner_home=home, guild_config=guild).role == "manager"
    operator = _Interaction(_User(OP), _Perms())
    assert perms.from_interaction(operator, owner_home=home, guild_config=None).role == "operator"
