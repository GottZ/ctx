"""The plugin as manager of Hermes' own configuration (4.0).

Members of a Discord server are kept apart from the operator by Hermes' configuration alone, in the routing
pattern Hermes documents (``multi-profile-gateways.md``, "a privileged profile and everyone else a restricted
one"): operator routes by ``user_id``, a guild route and a platform-wide catch-all route into restricted
profiles, admin lists for commands, ``approvals.approvers: []`` in the operator's profiles, and member roles
in Discord's allowlist. This package computes those entries (:mod:`.desired`), finds where Hermes reads
them (:mod:`.docpath`), changes only its own entries (:mod:`.reconcile`, :mod:`.ledger`), checks the
restricted profiles (:mod:`.restricted`), knows when routes are in force (:mod:`.liveness`) and writes in an
order that never admits a member before the routes that confine them are in force (:mod:`.apply`).

It writes only when an operator acts (``/policy`` or the CLI), through ``hermes_cli.config``.
"""
