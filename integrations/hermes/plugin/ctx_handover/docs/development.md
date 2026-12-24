# Development

[← ctx_handover](../README.md)

## Tests

```bash
# unit suites (fakes, the real session store and real git in temp dirs; the host contract comes from a Hermes checkout)
PYTHONPATH=/path/to/hermes-agent:integrations/hermes/plugin python -m pytest \
    integrations/hermes/plugin/ctx_handover/tests/unit -q
# lint + format + bandit rules (ruff.toml in this directory)
(cd integrations/hermes/plugin/ctx_handover && ruff check . && ruff format --check .)
# catalog checks
hermes plugins validate integrations/hermes/plugin/ctx_handover
```

`CTXH_SHARD=<i>/<n>` runs part `i` of `n` of a suite (every n-th test of the collected list); CI runs `unit` in two and
`integration` in three parts. `tests/unit/test_shards.py` checks that the parts are the whole suite and that both
workflows start every part. A new test needs no entry anywhere. Parts that run side by side need separate
`--basetemp` folders.

`tests/e2e/` drives two real gateways in a lab (two `HERMES_HOME`s, a fake model); it needs that lab running and is
not part of the unit run.

The suites run against either session store, whichever the Hermes checkout on `PYTHONPATH` has: the `SessionDB` class
(Hermes up to v0.23.2) or the storage interface (`persistence_assembly`, v0.23.3 and later), where the tests open the
store as the engine does (`tests/fakes/hoststore.py`). CI runs them against one pinned commit of each
(`HERMES_AGENT_SHA`, `HERMES_AGENT_SHA_STORAGE` in `.github/workflows/hermes-ctx-handover.yml`), and
`.github/workflows/hermes-ctx-handover-upstream.yml` runs them every day against Hermes' latest release and its main
branch. Put `TMPDIR` outside
every git repository and outside the dot folders of any home (the destination denylist protects those of every
account on the host, so a test tree under `~/.cache` makes return trips land elsewhere).

## Layout

```
__init__.py          register(): /handover, hermes handover, four hooks, the handover tool — no I/O
plugin.yaml, VERSION manifest (settings form = config_schema) and the single version source
engine/              the engine; it runs the same in the gateway, hermes serve, the CLI and the plugin host
  commands.py        /handover and hermes handover, hooks, composition with the engine
  surfaces.py        grammar, settings, confirmation, final and error texts
  progress.py        progress notice (post_message), terminal progress
  agent_tool.py      the handover tool
  continuation.py    the detached continuation run
  ctxrecords.py      optional ctx records (outbox)
  …                  session, planning, workspace, transport and orchestration modules
dashboard/           the signed /api/plugins/ctx_handover/v1 routes
tests/               unit, integration and lab suites
```
