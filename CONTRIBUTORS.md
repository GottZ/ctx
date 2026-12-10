# Contributors

ctx is built and maintained by the people listed below. Thanks to everyone
who has reported bugs, audited code, or sent patches.

## Maintainer

- **GottZ** ([@GottZ](https://github.com/GottZ)) — author, architecture, implementation.
  <hire@gottz.de>

## Bug Reports & External Audits

External reports — typically filed by Claude instances running ctx in someone
else's environment — that led to a fix landing in the repository.

- **Damien Moon** ([@DamieMoon](https://github.com/DamieMoon)) —
  [#3](https://github.com/GottZ/ctx/issues/3): root-cause analysis of the guard
  scheduler's `42P08` failure (`jsonb_build_object` with untyped bind
  parameters under pgx extended protocol on PostgreSQL 18). Reproduction,
  diagnosis, fix proposal, and in-repo precedent identification all delivered
  in one issue — went straight to the patch.
- **Damien Moon** ([@DamieMoon](https://github.com/DamieMoon)) —
  [#4](https://github.com/GottZ/ctx/issues/4): root-cause analysis of the
  digest scheduler's `22021` failure (byte-slice title truncation in
  `RunDigest` splits a multi-byte UTF-8 rune, leaving a dangling lead byte
  that PostgreSQL rejects). Standalone deterministic Go reproduction, live
  daemon symptom capture, fix diff, and identification of four latent sites
  with the same byte-slice idiom — all in one issue.
- **Damien Moon** ([@DamieMoon](https://github.com/DamieMoon)) —
  [#5](https://github.com/GottZ/ctx/issues/5) / PR
  [#6](https://github.com/GottZ/ctx/pull/6): `ctx init` wrote non-functional
  Claude Code hooks — the legacy flat `{type,command}` shape (silently ignored
  by current Claude Code, which requires the nested matcher-group form) plus a
  hardcoded `~/.claude/settings.json` that ignored `CLAUDE_CONFIG_DIR`. A/B/A
  probe-script reproduction isolating schema-vs-path, root-cause to the exact
  functions, and a verified fix delivered as a pull request.
- **Damien Moon** ([@DamieMoon](https://github.com/DamieMoon)) — PR
  [#46](https://github.com/GottZ/ctx/pull/46): on a CPU embed backend one
  large block turned every following `ctx query` into a 500 after the
  client's 120 s deadline — the background backfill only ran inside the
  dream loop (off by default), and the query path's inline backfill had a
  count cap but no time budget, so the slow block ate the caller's whole
  deadline and was memoized as a backend outage. Server and llama.cpp logs,
  a live before/after on the affected host, and the shipped fix: a
  dedicated embed-backfill arm that runs regardless of Dream, a wall-clock
  `sync_budget` for the query path, and a `caller_timeout` memo class that
  hands an overrunning block to the arm. Hardened with the arm staying
  inside the iterated tenant's scope window, opt-outs that restore the
  pre-PR paths, a pick that skips blocks no trusted backend can serve,
  no idle wait after a parked block, hot interval changes, and a test
  that pins the arm's wiring into `Run`. The review of this PR also
  surfaced a cross-tenant egress path in the existing dream-loop backfill,
  fixed separately in v5.23.1. Also PR
  [#47](https://github.com/GottZ/ctx/pull/47): a third wire protocol,
  `anthropic` — the native Messages API with prompt caching on the stable
  system prefix, effort control, SSE streaming with tool use for the web
  chat, Migration 155, probe, seed and wizard support — so a hosted-Claude
  install no longer needs a sampling-stripping sidecar in front of the
  OpenAI-compatible layer. Hardened with a closing call that keeps the tool
  definitions under `tool_choice: none`, a per-effort thinking reserve on
  `max_tokens`, validation of keys the Messages API rejects, no
  whitespace-only text blocks, and a tool-loop replay in the API's block
  order.
- **TurgutKural** ([@TurgutKural](https://github.com/TurgutKural)) — PR
  [#9](https://github.com/GottZ/ctx/pull/9): `/health` reported every cloud
  inference backend as down. The probe demanded HTTP 200 on `GET /`, which only
  local servers (llama.cpp, Ollama) answer — cloud APIs route nothing at their
  root and reply 404/405, so a perfectly healthy backend read as unreachable.
  Diagnosis and a pull request; the shipped fix keeps the reachability
  semantics he identified (any response below 500) and drops the credentials
  from the probe. Also PR
  [#10](https://github.com/GottZ/ctx/pull/10): `dream.language`, a hot-mutable
  server setting that makes the daily-synthesis report language configurable
  instead of hardcoded. Also PR
  [#11](https://github.com/GottZ/ctx/pull/11): cloud relays answer the dream
  link prompt in a named-wrapper drift form (`{"analysis": [...]}`) that the
  parser rejected; the shipped fix keeps his parser-side solution and leaves
  the wire format untouched. Also PR
  [#12](https://github.com/GottZ/ctx/pull/12): a fifth link-response drift
  form — deepseek-v4-flash collapses the array into a bare `{"<uuid>":
  "<type>"}` string map with no confidence field, losing every link in the
  cycle; the shipped fix keeps his recover-the-type approach and floor
  doctrine, hardened with entry discrimination so prose envelopes still
  surface as retryable parse errors. Also PR
  [#13](https://github.com/GottZ/ctx/pull/13): Voyage AI rerankers answer in
  their OpenAPI dialect (`data` container, `usage.total_tokens`), which the
  cohere-shaped client decoded to zero results — every Voyage call failed
  into the un-reranked fail-open order; the shipped fix keeps his
  prefer-results-fall-back-to-data approach, hardened with a probability→
  logit mapping at the wire boundary so Voyage's calibrated [0,1] scores
  survive the downstream sigmoid+blend unmangled. Also PR
  [#14](https://github.com/GottZ/ctx/pull/14): the embed twin of the same
  dialect — Voyage reports `usage.total_tokens` on `/v1/embeddings`, so
  every Voyage embed call went unmetered; the shipped fix keeps his
  prefer-prompt_tokens fallback, hardened with metering visibility and a
  discriminating precedence fixture. Also
  [#22](https://github.com/GottZ/ctx/issues/22): `sensitivity.Scan` flagged
  hash-labelled SHA-256 integrity hashes as `credentials` — the 64-hex rule's
  comment promised a surrounding-context check that did not exist in code,
  silently blocking release-note blocks from every `trust=public` backend;
  plus the `<descriptive placeholder>` assignment-value FP in the same file.
  The shipped fix implements his option 1 (hash-label context discriminator,
  documented as the safer choice over entropy gating in his own analysis)
  and extends the placeholder shapes with angle-bracket templates. Also PR
  [#24](https://github.com/GottZ/ctx/pull/24): a named wrapper holding only
  an empty link array (`{"classifications": []}`, deepseek-v4-flash via
  opencode.ai) hard-errored in the dream parser and burned a transient retry
  on a shape the model reproduces unchanged; the shipped fix keeps his
  "lone empty array = explicit no-links verdict" rule, hardened to decide the
  emptiness structurally (pretty-printed `[ ]` variants), to count keys on
  the raw text (duplicate keys cannot fake a lone array) and to accept the
  canonical prose-plus-empty-array relay shape while two-array wrappers keep
  retrying. Also PR [#25](https://github.com/GottZ/ctx/pull/25): the
  object-map drift form (qwen3.8) repeats the uuid as key and `target_id`,
  so five links overran the 400-token dream-eval cap and the whole evaluation
  was lost; the shipped fix keeps his 600 (re-measured with the Qwen3
  tokenizer at ≈1.5× the array form), turns the exact pin into a lower-bound
  guard and adds `cap_hit` / `links_parsed` llmlog telemetry so the next
  cap-truncation is countable instead of invisible. Also PR
  [#36](https://github.com/GottZ/ctx/pull/36): the dream candidate loop
  checked its aggregate cap only after a whole keyword batch had been
  appended, so cycles reached 28–29 candidates against the declared 25 and
  inflated every dream-eval prompt; the shipped fix keeps his pre-append
  guard, hardened with a pure fold helper whose table test discriminates the
  old and new folds (26–29 vs exactly 25) and with `candidates_capped`
  llmlog telemetry so a cap that fires is countable. Also PR
  [#44](https://github.com/GottZ/ctx/pull/44): a supersedes link re-classified
  to `topical`/`recurrent` by a later dream cycle left its target frozen as a
  `snapshot` — 27 of 38 live snapshots had no supersedes link left; the
  shipped fix keeps his reconcile-after-every-relation-change invariant,
  hardened with deadlock-free target locking (`FOR NO KEY UPDATE`, one
  id-ordered pass at transaction end), an exit hysteresis against
  quality-drift flip-flop, the operator's resolve-delete on the same
  reconcile, and Migration 154 that heals the existing orphans once.
- **DojoGenesis** ([@DojoGenesis](https://github.com/DojoGenesis)) —
  [#16](https://github.com/GottZ/ctx/issues/16) / PR
  [#17](https://github.com/GottZ/ctx/pull/17): first boot on a fresh database
  never seeded the backend pool — migration 062's UNIQUE swap
  (`uq_backends_name` → `uq_backends_scope_name`) left the bootstrap INSERT's
  `ON CONFLICT (name)` without an arbiter (SQLSTATE 42P10), so a brand-new
  install came up with an empty pool and a permanent 503 while populated
  deployments never hit the path. Deterministic reproduction, root-cause to
  the exact line, and a one-line fix with an integration regression test
  (red on the old code with the exact live SQLSTATE, green on the fix)
  delivered as a pull request. Also filed the fresh-install audit trio
  [#18](https://github.com/GottZ/ctx/issues/18) (bootstrap admin key missing
  from the compose environment block — G17 compose-gap class),
  [#19](https://github.com/GottZ/ctx/issues/19) (ops scripts assume the home
  deployment: container name, absolute paths, host CLI, corpus shape) and
  [#20](https://github.com/GottZ/ctx/issues/20) (pre-commit hook unparseable
  by stock macOS bash 3.2 — case arm inside `$( )`), each verified against
  the shipped artifacts. The #20 report's suggested grep rewrite shipped as
  the fix (v4.25.2), equivalence-proven against the old globs under real
  bash 3.2; the #18 report's compose declaration + first-run docs shipped in
  v4.25.3, and its G17-class framing directly surfaced the next instance
  (`CTX_SETTINGS_DISABLE`), closed in the same release; the #19 report's
  resolution order (env → compose-derived → literal) shipped in v4.25.5
  across all six ops scripts, together with its corpus-threshold SKIP split
  that turns test.sh into a fresh-install acceptance suite.
- **TresPies-source** ([@TresPies-source](https://github.com/TresPies-source)) —
  [#21](https://github.com/GottZ/ctx/issues/21): a `/v1`-suffixed
  `base_url` — the root shape every other OpenAI-compatible integration
  teaches — passed `backend-create` validation silently and then failed in
  three disconnected-looking ways (probe "unreachable", window discovery
  404 → fail-closed synthesis naming neither backend nor URL, chat 404),
  with a deterministic reproduction chaining all three symptoms to the one
  URL-shape slip. The shipped fix (v4.25.4) rejects a versioned root at
  create/update with a 422 naming the convention, for every openai- and
  rerank-protocol backend — the wire-path sweep the report prompted showed
  the doubling is not openrouter-specific.
- **derLonius** ([@W4-NERF](https://github.com/W4-NERF)) — PR
  [#23](https://github.com/GottZ/ctx/pull/23): the dream-temporal Phase-2 LLM
  review ran under a hardcoded 90 s ceiling that slow reasoning models
  (nemotron-super-trt, ~92 s on full prompts) exceed, silently dropping the
  LLM-found extra dates for that block version; the shipped feature keeps his
  hot-reloadable `dream.temporal_timeout` key with its byte-identical default,
  hardened with the `timeouts.dream` row-precedence documentation, a V16 sign
  check, a V16b cycle-budget warning and a wire-level test that pins both the
  call site and the precedence. Also PR
  [#32](https://github.com/GottZ/ctx/pull/32): the whole dream cycle ran
  under a hardcoded 700 s deadline that slow reasoning models overrun, so the
  tail stages timed out inside the cycle and the block was re-picked every
  cycle; the shipped feature keeps his hot `dream.cycle_timeout` key with
  its byte-identical default, hardened with the settings-registry
  description the v5 surface requires, a V16c sign-and-floor check, tests
  that pin all three consumption sites and the hot reload, a pick claim that
  now outlives the configured cycle, and precedence docs corrected for an
  outer-ceiling key. Also PR
  [#39](https://github.com/GottZ/ctx/pull/39): since the v5.0.0 pool
  migration, `model_map` params without a dedicated Options field —
  above all `chat_template_kwargs`, the only working thinking toggle on
  vLLM/LiteLLM-served models — were silently dropped before the wire, so
  dream-eval and query-temporal answers ran into the token cap truncated;
  the shipped fix carries unknown params through `Options.Extra` to the
  OpenAI wire path (backend `extra_body` keeps precedence), adds
  `CapLocked` so extraction phases keep their hard budget, a deterministic
  keyword fallback with a 12 h park instead of a 5-minute re-pick spin, a
  path-splitting tokenizer and an object-drift keyword parse — hardened
  with a deterministic, capped drift salvage, a synthetic-fixture test and
  a truthful park log, plus a web editor for per-row `model_map` params
  the passthrough made meaningful. Also PR
  [#42](https://github.com/GottZ/ctx/pull/42): a sparse model (Ornith 1.5
  returning 2 keywords where 5-8 were asked) hit the "too few" path on most
  blocks, burning the retries and then replacing its valid keywords with a
  tokenizer-only list; the shipped fix keeps his idea of topping the LLM
  keywords up with the deterministic tokenizer, hardened to run after the
  retries instead of short-circuiting them, to fill up to `MaxKeywords`, and
  to deduplicate case-insensitively and against the tokens of multi-word
  keywords, with mutation-tested pins for each rule. Also PR
  [#48](https://github.com/GottZ/ctx/pull/48): "Open in graph" in the block
  sidebar was offered for every block, so retrieval-excluded types (the
  topic map, checkpoints) and any stale deep link ended on a hard "Block not
  found" banner; the shipped fix keeps his server-side `graph_visible` verdict
  on `manage get` (membership in the very allowlist the ego route serves) and
  his soft 404 fallback that drops to the topic map only when there is no
  view to keep, hardened with an ego-parity integration test that a mutation
  turns red, a last-pick-wins guard in the detail panel (a late response
  could leave Delete aimed at a block other than the one shown), and
  precise grant/archival docs. Also PR
  [#52](https://github.com/GottZ/ctx/pull/52): the data repair of migration
  156 as shipped in 5.29.1/5.29.2 un-archived rows without looking at the
  partial unique indexes over live rows, so a database with an archived row
  beside a live twin of its title hit a 23505 that rolled the migration back
  and kept `ctxd` from booting, on every restart; the shipped fix keeps his
  amended repair — live-holder guards for both indexes, one row per slot, a
  person's guard-resolve verdict left standing, a `guard_repair` audit marker
  — and his amended-checksum registry through which the schema contract
  accepts the shipped file, hardened with a test that proves the returned rows
  reach the guard again (a mutation that keeps `guard_checked_at` turns it
  red), the shipped file kept byte for byte as a negative proof tied to the
  registry entry, and a check for databases that already ran it. Also
  [hermes-ctx-plugin](https://github.com/W4-NERF/hermes-ctx-plugin), his
  full Hermes memory provider for ctx whose `checkpoint.py` is an MPL-2.0
  port of `integrations/hermes/plugin/ctx_checkpoint`, offered for porting
  back; the review shipped four of its improvements as `ctx_checkpoint`
  0.5.1 — the `Authorization: Bearer|Basic|Digest` redaction gap (only the
  scheme word was masked, the credential stayed), an explicit
  `type: checkpoint` on every write, a no-op receipt for a batch without
  direct user/assistant text instead of blocking a required compaction for
  nothing, and a wall-clock budget with rate-limit backoff and a part cap.
  The whole provider was then imported into this repository (verbatim at
  1.7.1, commit `e9ae6010` under his authorship) and became the memory engine
  of `ctx_checkpoint` 0.6.0 (`integrations/hermes/plugin/ctx_checkpoint/memory`):
  recall, agent tools, built-in memory mirror, fact extraction with
  cross-compaction dedupe, session digests and the `hermes ctx_checkpoint` CLI,
  built from his long-term production use. Also PR
  [#51](https://github.com/GottZ/ctx/pull/51): checkpoint-chain fixes on that
  engine, checked against the answers ctx and Hermes' MCP dispatch really
  produce — Cyrillic and CJK transcripts crossed ctx's 50 KiB byte cap below
  the character limit and failed every checkpoint, source parts could push the
  head out of the head search, `team/alice:1` and `team:alice/1` shared one
  head, a staged `confirm_writes` store failed unnamed, and the chain writer's
  per-call budget never bounded an MCP call; the shipped `ctx_checkpoint`
  0.6.1 keeps his byte-capped splitter, the `checkpoint-head` tag filter, the
  hash-suffixed head titles, block ids from the `(id: …)` group only, the named
  `confirm_writes` refusal and the bounded MCP dispatch, hardened with a lookup
  under the 0.6.0 title so existing chains (Hermes' `local-<sha256>` sessions)
  continue, `/stop` reaching bounded calls, and REST availability from
  `rest_base_url`. Also PR
  [#53](https://github.com/GottZ/ctx/pull/53): under `transport: rest` a proxy,
  error page or wrong `rest_base_url` that echoed the request's `X-Context-Key`
  put the key into `CtxApiError` texts, log lines, `exc_info` tracebacks and,
  through tool errors, the model context, and a re-initialized provider kept its
  previous client, key and caches; the shipped `ctx_checkpoint` 0.6.2 keeps his
  redaction in `CtxClient` (error bodies, codes outside the reject vocabulary,
  reasons, connection errors and HTTP 200 failure envelopes, before the cut and
  without the chained original), the connect reset, the prefetch generation
  counter, the warm-up pin and the manifest cache bound to the last verified
  binding, with four CodeRabbit rounds worked through by himself (three
  answered with commits, one with an argument that held) — hardened
  with redaction of `http.client` exceptions and control-character header
  errors, a client that refuses redirects (urllib carried the key to the
  `Location`), successful answers left untouched when they carry an `error`
  key, a single client read in `prefetch()`, the bound key redacted from
  checkpoint, mirror, fact and digest writes, a digest instead of the key in
  the binding identity, and tests for the `env_secret` raise on re-init and the
  skill's version lockstep.
- **Sahil_SS9** ([@Sahil-SS9](https://github.com/Sahil-SS9)) — PR
  [#606](https://github.com/GottZ/ctx/pull/606): the `-race` item of
  [#369](https://github.com/GottZ/ctx/issues/369) — a test set and restored
  the embed-backfill arm's poll interval while loops the tests had only
  cancelled, never joined, could still be reading it. Beyond the reported
  race (the test's own loop against the restore) he found a second one, a
  finished loop of an earlier test against the set, which is why joining
  only the reported test was not enough; the shipped change is his as
  submitted: one helper that cancels and waits, used by all 14 test
  launches of the arm. The maintainers carried it to the distiller loops
  in [#615](https://github.com/GottZ/ctx/pull/615).
  Also PR [#607](https://github.com/GottZ/ctx/pull/607): the title floor
  ([#528](https://github.com/GottZ/ctx/issues/528)) placed a block whose
  title equals the question only when no other candidate's title contained
  it, so a member of a family numbered without padding, a version or a date
  written without separators was never placed (`… part 1270` contains
  `… part 127`, `ctx v5.70.1` contains `ctx v5.7`), and behind a leading
  phrase (`show me "Notes v1?"`) the floor chose the twin without the
  marks; the shipped fix keeps his containment scan that steps one rune at
  a time and his twin order behind a phrase, and narrows his token-boundary
  rule to the number cut (a containment is ignored only where a digit of
  the question stands right beside a digit of the title), so a title that
  extends the question by letters (`Deployment runbook`,
  `Backupstrategie 2026`, `東京タワー`) keeps the guard — hardened with a
  pin for an overlapping occurrence and with two titles equal to the rest
  as typed naming nothing. Also PR
  [#608](https://github.com/GottZ/ctx/pull/608): a tag longer than the GIN
  index's entry limit (about 2 700 bytes) failed the statement with
  `54000` and answered `500 internal`, the class a client retries and the
  server logs at ERROR
  ([#569](https://github.com/GottZ/ctx/issues/569)); the shipped fix keeps
  his fixed cap of 2 000 bytes, which does not depend on how well a tag
  compresses, checked before the statement on every client path that writes
  tags (store, batch, update, blob, ingest, issue writes), hardened with the
  same check inside the store functions, so a confirm of a card staged
  before the cap answers `413 size_cap` instead of 500 and a batch store
  item over the cap is refused before the batch's transaction, with tests
  on MCP `store_batch`, `blob_store`, staged keys and the multi-byte edge,
  and with per-transport docs. Also PR
  [#609](https://github.com/GottZ/ctx/pull/609): with
  `dream.json_mode=strict` the keyword call forces a JSON object on a prompt
  that asks for an array, the model wraps the array, and the parser's
  salvage stored the object key as a keyword — `concepts` on 692 of 2 609
  blocks ([#604](https://github.com/GottZ/ctx/issues/604)); the shipped fix
  is his parser change as submitted: an object whose one array of strings
  is the answer is read as that array, and the salvage never takes an
  object key as a keyword. Also PR
  [#610](https://github.com/GottZ/ctx/pull/610): `forge.api_base` accepted
  a query or a fragment, so the API path appended to it landed there and
  every request, a push with its token included, went to the host's root;
  it also stored host forms the deny-list does not recognise (fullwidth
  digits, `127.1`, `0x7f.0.0.1`, a trailing dot, a zoned link-local
  literal) and control characters in any forge value
  ([#509](https://github.com/GottZ/ctx/issues/509)); the shipped fix keeps
  his write-time refusal of all three — a host must be a plain ASCII DNS
  name or a canonical IP literal, with no resolver in the write path —
  hardened with `forge.owner` and `forge.repo` limited to GitHub names
  (both go into the request path), one shared check that the sync run
  applies to a stored row before its first request, with the refusal shown
  on the project under a backoff, and one table of 118 values run through
  the check, the API and the sync run. Also PR
  [#611](https://github.com/GottZ/ctx/pull/611): a project re-init returned
  the existing project through the idempotent exit before anything read the
  tenant's status, so during a tenant delete it answered `200` with a
  project the delete was about to prune
  ([#593](https://github.com/GottZ/ctx/issues/593)); the shipped fix keeps
  his tenant lock and status read as the first statement of the create —
  `409` for a tenant whose delete has begun, and every path in the delete's
  lock order (tenant, then project) — hardened with the same rule (such a
  tenant takes nothing new) for a `project-provision` re-run, a new API key
  and a model consumer or its reactivation (a key created after the
  delete's key step used to stop the delete at the tenant row), and with a
  test that observes the wait on the delete's mark instead of inferring it
  from a quiet interval. Also PR
  [#612](https://github.com/GottZ/ctx/pull/612): the temporal afterwork
  queued one insert per time anchor and dimension — 1 248 statements for a
  content with 155 dates, all under the block's temporal turn and row
  lock — and sent the content twice, hashed by the server each time
  ([#451](https://github.com/GottZ/ctx/issues/451)); the shipped change is
  his as submitted: one insert of all rows from three arrays that keeps the
  first of two equal rows as before, and a SHA-256 computed once in Go,
  proven by a differential test of every temporal writer against the old
  batch (0 to 155 dates) and measured at 37–39 ms → 15–16 ms and
  1 249 → 2 statements for 50 KB with 155 dates. Also PR
  [#613](https://github.com/GottZ/ctx/pull/613): Hermes moved
  `_connection_identity` twice (0.23.6, 1.0.0) and its compat map covers
  neither move, so `ctx_checkpoint`'s import failed silently and two
  `mcp_servers` entries Hermes treats as one connection got two checkpoint
  states ([#579](https://github.com/GottZ/ctx/issues/579)); the shipped
  `ctx_checkpoint` 0.20.1 keeps his literal imports of all three homes,
  which `hermes plugins validate` can see, and his test moves, hardened
  with the MCP-loop tests running on Hermes 0.23.6 (only 1.0.0 still skips
  them) and a bounded ctx call that acts for the calling thread without
  Hermes' compat finder (`tools.context` before `tools.interrupt`). Also PR
  [#614](https://github.com/GottZ/ctx/pull/614): Hermes main passes its
  attachment step a second argument (`files_only`), and the
  `ctx_discord_policy` contract suite's one-argument test double failed
  every test that reached a member's turn with a `TypeError` — the bulk of
  the nightly findings in [#602](https://github.com/GottZ/ctx/issues/602);
  the shipped change keeps his double that fits the releases before and
  main and his reply test that reads which behaviour this Hermes has (a
  replied-to file noted by path on main, inlined before), hardened with the
  upstream change dated to its merge, a check of the note and the path, and
  the counter-case of the member's own file, which every Hermes still
  inlines.

## How to be listed

Open an issue, send a PR, or otherwise help land a change. We add you here
when your work is merged. Use a `Reported-by:` / `Co-Authored-By:` trailer in
the commit if you want a specific name/email recorded.
