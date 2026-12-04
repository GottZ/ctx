"""A Hermes stand-in for the settings page backend (``dsp.web.routes.HermesBackend``)."""

from __future__ import annotations

from dataclasses import dataclass, field

OP = "900000000000000011"


@dataclass
class FakeCheck:
    name: str
    problems: tuple = ()

    @property
    def ok(self) -> bool:
        return not self.problems


@dataclass
class FakeReport:
    """The shape of ``dsp.managed.apply.Report`` the page reads."""

    changes: list = field(default_factory=list)       # lines
    problems: list = field(default_factory=list)
    notes: list = field(default_factory=list)
    admitted: list = field(default_factory=list)
    let_in: list = field(default_factory=list)         # what Hermes' configuration holds now (the ledger)
    pending: dict = field(default_factory=dict)
    restart_needed: bool = False
    checks: dict = field(default_factory=dict)

    def lines(self) -> list:
        return list(self.changes)


class FakeBackend:
    """What the routes ask Hermes for, recorded and controllable per test."""

    def __init__(self) -> None:
        self.settings: dict = {"operators": [OP]}
        self.unreadable = False
        self.managed = False
        self.writes: list[dict] = []
        self.events: list = []
        self.spill = {"enabled": True, "max_chars": 10000}
        self.token = None
        self.report = FakeReport()
        self.reconcile_error = None
        self.reconciled: list = []
        self.profile_checks: dict = {}               # name -> problems
        self.checked: list = []

    def read_settings(self) -> dict:
        if self.unreadable:
            raise PermissionError("config.yaml could not be read")
        return dict(self.settings)

    def write_settings(self, values) -> list:
        if self.managed:
            raise PermissionError("this Hermes is managed by a package manager")
        self.writes.append(dict(values))
        changed = sorted(k for k, v in values.items() if self.settings.get(k) != v)
        self.settings.update(values)
        return changed

    def settings_changed(self, written) -> None:
        self.events.append(list(written))

    def spill_config(self):
        return self.spill

    def tokens(self):
        return self.token

    def reconcile(self, bot, root):
        self.reconciled.append(bot)
        if self.reconcile_error is not None:
            raise self.reconcile_error
        return self.report

    def check_profile(self, name, root):
        self.checked.append(name)
        return FakeCheck(name, tuple(self.profile_checks.get(name, ())))
