# Development

## Building

```bash
go build -o ctx ./cmd/ctx/           # CLI
go build -o ctxd ./cmd/ctxd/         # Daemon
go test ./... -short                  # Unit tests
```

The CLI (`cmd/ctx`) never depends on the frontend. Plain `go build` / `go install .../cmd/ctxd` need no Bun and produce a binary that serves a 503 placeholder instead of the UI — `docker compose build ctx` is the channel that ships the real UI.

## Platforms

ctx ships and runs as a Linux container image (`go/Dockerfile`, docker-compose);
that is the only supported runtime. The source tree nevertheless cross-compiles
for every target the release matrix publishes — `linux`, `darwin` and `windows`
on `amd64`/`arm64` — and CI gates it: the `cross-compile` job runs
`go build ./... && go vet ./...` for `windows/amd64` and `darwin/arm64` on a
Linux runner, and `windows-unit-tests` runs the two packages with a
windows-tagged implementation natively on `windows-latest` (issue #40, bug 4).

Platform-specific code lives behind `//go:build unix` / `//go:build windows`
file pairs, not behind runtime checks: `internal/embedmigration/disk_{unix,windows}.go`
(statfs vs. `GetDiskFreeSpaceEx`) and `internal/goldbench/dumpfile_{unix,windows}.go`
(`O_NOFOLLOW` + `flock` vs. `LockFileEx`). Tests that need Unix signals carry the
`unix` tag as well. One documented gap: Windows has no `O_NOFOLLOW`, so the
goldbench dump-file symlink guard is a unix-only property.

To check a change locally before pushing:

```bash
cd go && GOOS=windows GOARCH=amd64 go build ./... && GOOS=windows GOARCH=amd64 go vet ./...
```

## Web UI (Svelte 5 + TypeScript + Vite, Bun)

The admin SPA lives in `go/web/` and is embedded into the ctxd binary via `go:embed`. The Docker image builds it in its own stage (`oven/bun:1.3-alpine`, `bun install --frozen-lockfile`, `svelte-check` gate).

```bash
cd go/web
bun install                           # once; bun.lock is committed
bun run dev                           # Vite on :5173, proxies /api → ctxd
bun run check && bun run build        # typecheck + production build into dist/
```

The dev proxy targets `http://localhost:8080`; the compose ctx service publishes no ports by default — add a local port mapping (see `docker-compose.override.yml.example`) and override with `CTX_DEV_PROXY=http://127.0.0.1:<port>` if you map a different port.

### Shell & theming

All surfaces theme from one token set (Tokyo-Night-adjacent dark + a light counterpart) via a `data-theme` attribute on `<html>`. The preference (`system`/`light`/`dark`) is detected from `prefers-color-scheme`, follows the OS by default, and persists in `localStorage`; a render-blocking, `script-src 'self'`-compliant boot script (`/theme-boot.js`) applies it before first paint (no dark-flash). A three-segment toggle in the nav-rail footer switches it.

The shell is a collapsible left **nav rail** (icon-only on narrow desktops, an off-canvas drawer with focus-trap on mobile). Rail entries are **role-adaptive** — filtered from the caller's `whoami` capabilities, so a member sees the corpus areas while admins additionally get tenant/server sections. The rail footer carries an **identity badge** (API-key label, owning tenant, role badge owner/admin/member, read-only marker when the key has no writable scope). Each area declares a layout mode: reading surfaces (Settings/Status) stay centered at a readable measure, canvas/master-detail areas (Graph/Blocks/Chat) use the full viewport width. Empty results render a guiding empty state with an onboarding CTA. `/` lands each tier on its home area — members on a `/home` capability screen, higher tiers on the status dashboard — and a client-side tier guard redirects a forbidden deep link back there (visibility only; the real authorization stays server-side).

### Typography & design system

One design-token set (`go/web/tokens/tokens.json` → generated `src/styles/tokens.css`, drift-gated) drives every surface; a family-scoped Stylelint ratchet forbids off-token colour/box/motion/typography literals. The aesthetic direction is **"instrument panel with its own voice"**: a self-hosted characterful monospace carries the wordmark, headings and number-dense surfaces (status tiles, counts, table figures, code), while the body stays a quiet system stack.

The mono is **JetBrains Mono v2.304** (SIL Open Font License 1.1; the licence ships next to the font at `go/web/public/fonts/OFL.txt`, as the OFL requires), self-hosted as **one variable woff2** (weight axis 100–800, ~111 KB — covers the 400/500/600 weights in use from real glyphs, no font-synthesis). It is declared `@font-face { font-display: block }` in `app.css`, preloaded in `index.html`, and served same-origin so the CSP `font-src 'self'` covers it with no external request. Applied purely through the `--font-mono` token (which now lists `'JetBrains Mono'` first), so every existing mono surface inherits the character with no per-component change. Bundling the font also makes UI-text rendering deterministic across environments — it removes the system-mono variance the old `ui-monospace` fallback stack carried, which is why the visual baselines only ever needed the container before.

**Motion & the signature element.** All transitions run on the motion tokens (`--dur-1`/`--dur-2`/`--ease`); the three long component animations (login rise, chat streaming cursor, wordmark pulse) stay component-local but are switch-off-able. A single global `@media (prefers-reduced-motion: reduce)` guard in `app.css` zeros every animation- and transition-duration via `*` — one place, no per-component opt-in needed. Following the "spend your boldness in one place" rule the UI carries exactly **one** signature element: the wordmark's blinking terminal cursor (`Wordmark.svelte`), a decorative pulse marked `aria-hidden` so it never enters the accessible link name (which stays a deterministic `"ctx"`). That abschaltbarkeit is a gate, not a promise: a **reduced-motion walk** (`go/web/e2e/contract/reduced-motion.ts`, driven by `reduced-motion.spec.ts`) emulates `prefers-reduced-motion: reduce`, sweeps every element and asserts none carries a running duration — with the signature asserted silenceable by name. Removing the global guard turns it red (the button/input transitions depend on it alone). A signature animation is otherwise held to the same 0-pixel visual gate as everything else: it must render its captured (`animations:'disabled'`) frame identically and must not add per-frame repaint load that jitters concurrent captures — the reason the cursor stays a discrete two-step `visibility` blink rather than a continuous opacity pulse.

### Areas

- **Settings** — renders the full [Settings API](api.md#settings-api) catalog generically from registry metadata: one category card per key prefix, widgets dispatched by registry type (an unknown future type degrades to read-only), source badge (`default`/`env`/`db`, and `install` for `dream.enabled` and `search.leave_out_never_ranked` on a database installed with them on) and env-var name per field. Hot and `coupled:embed-cache` keys edit live (one `PUT` per changed key, a `422` lands inline); restart/coupled keys render read-only. Fields with a `db` override get a reset affordance. The three cross-field rules (thresholds, dual-runner `num_ctx`, `blend_weight`×graph) are mirrored client-side as inline previews while the server-side candidate build stays authoritative. Includes the **Backends** sub-route (`/settings/backends`) — backend-pool editor with a trust dropdown + elevation-confirm dialog, roles multi-select, model_map line editor with a per-row params JSON editor (free object, validated client-side; any key is meaningful since the generic wire passthrough — `chat_template_kwargs`, `think`, `max_tokens`, provider knobs), priority up/down and per-row reachability test — plus the write-only **secrets vault** with reference tracking.
- **Graph** (`/graph?focus=<uuid>`, deep-linkable) — renders dream-link ego networks via sigma (WebGL) over one graphology multigraph instance (dream and structural edges can share a directed pair; the client already consumes the additive `structural_edges`/`struct_rels`/`origins` wire fields tolerantly and shows them default-visible — server-side delivery lands with the graph-structural backend waves) (deliberately outside Svelte reactivity — the runes proxy overhead on thousands of node objects is the documented reason). Entry is the FTS search; a hit/node click focuses that block's ego net (`GET /api/graph/ego`, 2 hops). Double-clicking a node expands it (+1 hop merge); the layout is ForceAtlas2 in a web worker (Blob-URL — CSP carries `worker-src blob:`), running 3–10s scaled by graph size after every merge. Client memory is hard-capped: over 5000 nodes / 20000 edges the nodes farthest from focus (BFS distance, LRU tie-break) are evicted down to 4000 — pinned nodes and focus survive. One filter state (link class, min confidence, category, created window) drives both sides: loaded elements filter instantly through the sigma reducers (zero server roundtrips) while new fetches mirror the filters as ego-query params. The link-class (dream + structural) and category filters render as compact multi-select dropdowns — all/none quick actions, per-row `only` isolation, the trigger summarising the selection (accent-marked when filtering); the link-class list doubles as the edge legend (swatches mirror the canvas form language), and the category default (empty allowlist = everything visible) presents as all-checked. A `labels` toggle in the meta-row hides the canvas node labels for dense graphs (display option, survives a filter reset; hover boxes and open-window highlights keep their labels — sigma 4 style rules light them independently of the toggle, `src/lib/graph/sigma-styles.ts`). Single-click opens the node's floating detail window (content lazy through scope-checked `manage get`; content renders as a text node, never `{@html}`); a search-hit pick centres AND opens it through the same path. Shift+mouse-wheel rotates the camera (two-finger touch rotation is native sigma); plain wheel keeps zooming.
  **Pluggable renderers (RV1):** the ego view can render through four engines over the SAME graphology instance, switched live from a meta-row select (choice persists in localStorage; default stays sigma). Each renderer is a lazily imported Svelte component behind a shared contract (`src/lib/graph/renderers.ts`: props + `resetCamera()`/`refresh()`, capability flags `labels`/`ownsLayout`/`threeD`); the buffer renderers consume `src/lib/graph/render-buffers.ts` (graphology → typed arrays with baked colors, filter visibility incl. the hidden-endpoint rule, and `hop`/`createdAt` as semantic z sources) and track FA2 layout motion through graphology attribute events (rAF-throttled). The engines: **sigma** (default, sigma 4 — WebGL labels, theme-fixed hover/highlight backdrops and curved structural arrows as declarative styles, the e2e semantics hook), **cosmos** (`@cosmos.gl/graph`, GPU force layout + rendering; it owns the layout, so the page pauses the FA2 worker while active and positions never write back to graphology), **deck** (deck.gl Orthographic 2D with an optional Orbit 3D toggle — z is semantic: hop rings step downwards), and **three** (three.js 2.5D — instanced spheres + line segments, an in-canvas `z:` select maps depth to hop distance, created-at time, or flat). Non-sigma renderers show labels only as hover tooltips (the `labels` toggle disables itself via the capability flag). Purpose: an in-product shootout of the 2026-08 graph-viz research shortlist on real corpora before committing to a successor stack; the renderer chunks load only when selected (the first-load budget is untouched).
- **Blocks** — corpus browser: full-text search + category/tag/type/scope facets + a sensitivity-badged, keyset-paginated newest-first list over the scope-gated `/api/search`, a detail panel, and create/edit/delete over `/api/store` + `manage update`/`delete` (sensitivity-downgrade + delete confirms). The type facet lists the registry (`GET /api/types`) and sends the picked names as `types`; none picked leaves the choice to the server, and an empty text search names the types the answer reports as left out (`filters.types_exclude`) and offers them. Everything but the scope chip travels in the URL (`?q=&category=&tag=&type=`): a reload keeps it, a link carries it. The chip narrows only the rows that are loaded. A new search aborts the one it overtakes, also on the server.
- **Status** dashboard + SSE live stream — health, disable-profile quick-toggles, dream queue, backend pool, dispatch and LLM telemetry. The dream tile carries the **re-dream back-off histogram** (the `ctx dream stats` view: policy line + one bar per occupied `dream_eval_count` level with its effective cooldown), fetched from the `dream-stats` manage action and refetched only when `last_cycle_at` moves (throttled — the distribution is an O(n) GROUP BY server-side).
- **Chat** (`/chat`) — streams a turn from [`POST /api/chat/stream`](api.md#web-chat-sessions) over fetch + `eventsource-parser` (no reconnect — a turn is one-shot). The thread shows the user message, collapsible tool-call cards, the streamed assistant answer and a backend badge; the streamed turn stays in view until the stored one was read, a failed turn's partial included. Assistant markdown goes through **markdown-it `html:false` + DOMPurify**, with `[title](ctx:<id>)` citations rewritten to `/graph?focus=<id>` BEFORE sanitizing (raw HTML in a quoted block is escaped, never parsed; `markdown.ts` carries the XSS suite). A turn is abortable and aborts on navigate-away/`beforeunload` (frees the single llama.cpp slot). A status line at the input shows the last turn's token use against the row's window and its tokens per second, and warns when the open chat would send stored tool results below today's floor of their scopes (issue #750: no dialog, no block; a warning sent past stays muted while it is unchanged).
- **Admin / tenant areas** — the server-admin **tenant register** (`/admin`), tenant detail pages with per-scope quota forms plus a **cross-tenant read-grants** panel (list/create/revoke the scope grants where the tenant is the grantee), and the tenant-admin **keys** area (`/tenant`) that lists/creates/revokes keys (show-once plaintext reveal, self-revoke guard) with a quota card and scope self-provisioning. Server-admins also drive a guided **project-provisioning wizard** from `/admin` that sequences the existing compound over three steps — the atomic `tenant-create` (tenant + main scope + owner key), a repo `scope-create`, and a K12 **agent-key** mint (home = the repo scope, `allowed_scopes=[]`, `write_scopes=[]`) — with an alternative entry that adds a repo scope + agent key to an existing tenant (two calls); each key is revealed once and the flow resumes mid-way after an abort (the repo scope already exists). The tenant-admin **backend pool** (`/tenant/backends`, inherits the `/tenant` tenant-admin guard) reuses the settings backend-pool editor in a tenant-scoped variant (pool only; the secrets vault stays server-admin). See [multi-tenancy](multi-tenancy.md#self-service-onboarding-v411). Server-admins also manage the **block-type registry** (`/admin/types`, inherits the `/admin` server-admin guard) — a declarative form over each type's classification policy (retrieval/guard/dream/structural-parent) built on the shared table + modal primitives; builtin `_global` types are delete-protected (control disabled UI-side, server 409 is the gate) and a server-side 422 keeps the form open with the input intact (draft-preserving field errors).
- **Workflow** (`/issues`, `/issues/:id`, `/board`) — the project issue surface, **GA since v4.3.0** (the `Workflow` rail section and the `/home` tile show once `whoami.capabilities.workflow` is true — statically true today; a later per-tenant gate changes only the value, not the read site). `/issues` is a **virtualized** issue list (hand-rolled fixed-height DOM windowing over the shared Table primitive, <200 live rows at the 50k keyset cap) with a filter bar (workflow-status / labels / full-text `q`), a 0/1/N project picker and **lossless URL state** (filters survive reload and deep-link); browse mode keyset-appends while search shows a Top-N with the load-more affordance structurally suppressed. It is read-only — every write lives in the detail. `/issues/:id` is the full issue: the markdown body and every comment render through the shared sanitized markdown path (markdown-it `html:false` + DOMPurify, the same single sink as chat), a comment composer, a status-transition confirm dialog (a `422` stays visible and keeps the selection), and title edit — all gated by a **fail-closed** writable derivation (a read-only banner when the scope is not writable); plus a sync-state badge (5 known verdicts + an unknown fallback) and a uniform `404` → empty state (no redirect loop). `/board` is a **read-only kanban** over the same `…/board` wire the CLI [`ctx kanban`](cli.md#board) eats: the status columns come straight from the wire in wire order (== the type-config status order, never hardcoded), each with its wire count; the open/closed/unmapped verdict is joined from the registry (`GET /api/types` → `config.workflow.terminal` — the board wire carries no category), so terminal columns start **collapsed** (count visible, expandable) and a status the registry does not know renders as a read-only `unmapped` column instead of being dropped. Each column keyset-windows its own cards (per-column resume cursor; the count is the wire aggregate, so a column shows "30 of 10 000" with a bounded DOM). A **writable** board (fail-closed: the caller may write the project scope) turns each card into a drag source and each column into a drop target — a drop is an **optimistic** status transition (the card moves at once, then a `PATCH /api/project/{id}/issues/{block_id}` confirms; a `409`/`422` rolls the card back and re-reads the board wire so it reflects the registry truth), with a full mouse-free path (a per-card Move dialog that picks the target column). A read-only board keeps the U07 render (no drop targets, no Move affordance). The shell runs `/board` in a `board` layout mode (full-bleed + horizontal scroll) and reserves the `/webhooks` server prefix for the forge-sync receiver (W13). **Live updates** ride the member SSE domain-event stream ([`GET /api/project/events`](api.md), Achse-03-W9 — ids-only frames, scope-filtered per key) through a `LiveSource` (`go/web/src/lib/workflow/live.ts`) that debounces a frame burst into one refetch (a targeted-id frame reloads the affected list head / the viewed issue; an `issues-bulk` or `resync` frame reloads once, never count-many); the 10 s visibility-paused **poll stays the permanent fallback** whenever the stream is not open (429 cap / abort / revoke). SSE reuses the Bearer-capable `SseClient` (fetch + `eventsource-parser`), not a native `EventSource` (which cannot carry the `Authorization` header). On mobile (< SM) the detail renders as a full-bleed G6 sheet and the board becomes a single-column pager (U09); on desktop a board card opens the issue in a floating window (shared `lib/windows`).

## Testing

```bash
bash state.sh                       # Live system state
bash test.sh --with-ollama          # 18 system + retrieval + MCP tests
bash eval.sh                        # 47 eval tests (baseline regression)
bash eval.sh --update-baseline      # Set a new baseline
bash eval.sh --no-warmup            # Skip the unscored warm-up pass (development runs)
bash deadcode.sh                    # Unreachable-code gate against go/deadcode-allow.txt
bash deadcode.sh testonly           # Test-only ratchet against go/deadcode-testonly-allow.txt
cd go && go test ./... -short       # Go unit tests
bash go/gates.sh wave               # Gates selected by the diff (see "Gates by impact" below)
bash coverage.sh                    # Go coverage across all suites (see Coverage below)
```

`deadcode.sh` needs `go install golang.org/x/tools/cmd/deadcode@v0.52.0` (the same
pin the CI `lint` job installs). It also runs from `.hooks/pre-push` — as a hint,
not a block, when the tool is missing locally. CI is the authority.

**Allowlist doctrine: keeping a dead symbol means writing a line with a reason.**
`go/deadcode-allow.txt` is TAB-separated, `<path><TAB><symbol><TAB># <reason>`, and
the reason column is mandatory, so "we keep this" shows up as a decision in the
diff. The gate blocks in both directions: a new unreachable symbol that is not
listed, **and** a listed line whose symbol became reachable again (delete the line
— an allowlist that only grows is a lid, not a policy). `deadcode` only sees
functions; constants, vars, types and struct fields are covered by the `unused`
linter in `.golangci.yml`, whose form of the same doctrine is a
`//nolint:unused // <reason>` at the declaration.

**Lint runs with `//go:build integration` included** (`run.build-tags` in
`.golangci.yml`, since NZ-1): CI job `lint`, `.hooks/pre-commit` and a local
`golangci-lint run` all lint the tagged tree in the same single run — the tagged
run is a superset, the tree carries no `!integration` file. Before that the
tagged half was invisible and collected 111 findings, three of them depguard
layer violations. Two consequences: a symbol read only from an integration test
now counts as used (no `//nolint:unused` line needed for that case), and an
integration test is held to the same linters as any other file.

**Second ratchet: `bash deadcode.sh testonly`.** Same package set, same doctrine,
one flag less — the run without `-test` answers the other question: which
production symbols are alive *only* because a test calls them (class T). Its
policy file is `go/deadcode-testonly-allow.txt`, one line per symbol with a
mandatory reason, blocking in both directions. The testonly run subtracts
`go/deadcode-allow.txt` from its findings, so no symbol is ever carried in two
files; that subtraction is exact only while the first gate is green, which is why
CI and `.hooks/pre-push` run the two modes in that order. The ratchet reaches
**functions and methods only**: a package-level var, const or type used solely
from a `_test.go` shows up in neither tool — `deadcode` reports funcs, and
`unused` counts a use from a test as a use and stays silent on exported
identifiers. That class has no gate; measured, not assumed (T02-13).

**Integration containers and the reaper.** `internal/testdb` starts one
Postgres container per test binary and leaves its removal to the
Testcontainers reaper (Ryuk). Each test binary has a Testcontainers session of
its own (`TESTCONTAINERS_SESSION_ID`, set in `testdb/session.go` unless the
environment names one), and with it its own reaper: 10 s after the process is
gone the reaper removes the container and ends. By default all test binaries
of one `go test` invocation share a session, and a package whose first
container started just as the reaper of the package before went down lost the
container to it. If the database does not come up, the first test that needs
it fails with the reason and the others of the package are skipped.

**Integration tests against the production image.** `CTX_TEST_PG_IMAGE` names
the image `internal/testdb` starts; unset, it is `timescale/timescaledb-ha:pg18.6-ts2.31.0-r598.1`,
the image of CI's per-PR integration jobs. Set to `pgvector-timescaledb:pg18`
(built from `db-image/`, the image a deployment runs), any integration package
runs against the production image. `testdb` takes the name as given, without a
fallback, so the image has to exist locally first (it is not published):

```bash
docker build -t pgvector-timescaledb:pg18 db-image
cd go && CTX_TEST_PG_IMAGE=pgvector-timescaledb:pg18 go test -tags=integration -p 1 -count=1 -timeout 30m ./internal/store/
```

**The nightly job on the production image.** CI's job
`integration-production-image` (schedule and `workflow_dispatch` only, never a
required check) builds this image from `db-image/` in each of its shards and
runs on it every package whose integration tests start a database container:
every test binary that links `internal/testdb` or the Testcontainers postgres
module under `-tags=integration`, computed at run time, so a new package joins
by itself. The shard table, the `rest` shard (every such package no other shard
names) and the timeouts are in `.github/scripts/production-image.sh`; the job
reads its matrix from there. `store`, `handler`, `guard` and `events` run in
parts ("A package in parts" below), and
`integration-production-image-complete` checks that the parts ran every test
once. Three commands of that script keep a run from
passing on the wrong image: `probe` starts the built image once, writes its
version, `pg_jit_available()`, `random_page_cost`, `work_mem`,
`effective_cache_size` and collation to the log and the job summary, and fails
without JIT; `containers` fails unless every container the tests started (the
Testcontainers reaper aside) came from `CTX_TEST_PG_IMAGE` (`testdb` would
start the CI image if the variable were empty); `jit-tests` fails when a test
skipped for want of JIT, or when one of the three JIT tests named below did not
run in the shard of `internal/store` (of its parts, `complete` checks that one
ran it). Each command runs locally as in the job:

```bash
CTX_TEST_PG_IMAGE=pgvector-timescaledb:pg18 bash .github/scripts/production-image.sh probe
bash .github/scripts/production-image.sh packages rest
```

A dispatch runs it on any branch (`publish_images=false` keeps the image job
off; a branch never publishes anyway, only the current tip of root does). It
runs the whole nightly set next to the per-PR jobs — this job, the miss rate
below, the web live tier, the LHCI and trend jobs, the SDK smoke:

```bash
gh workflow run ci.yml --ref <branch> -f publish_images=false
```

The job is expected green. A test that is red there and green in the per-PR
jobs is a finding about one of the differences below: run it on each image with
the other image's setting (further down) to tell an image artefact from a
result of the planner input.

**The miss rate of the guard's vector search, every night.** What a search
through the HNSW index finds is a rate, not a test result: the graph is random
and cannot be seeded, and now and then one holds the duplicate out of reach of
every search window (issue #783). The per-PR gate `TestIJRecallFilteredANN`
therefore asserts only what does not depend on the graph (the plans, what the
search misses without the iterative scan, that `ctx_guard_check` turns it on),
and CI's job `guard-index-miss-rate` (schedule and `workflow_dispatch` only)
runs `TestGuardIndexMissRate`: it grows 240 fresh graphs, each about a tenth
the size of the gate's fixture, asks each for the duplicate through the guard's
own index route, at the guard's window and at pgvector's default of 40, and
fails when more graphs miss it than the baseline in the test explains (Fisher's
exact test, one-sided, p < 0.001). With the baseline of 2 in 913 the alarm
rings from 7 misses on: a rate of 4 % turns more than four nights in five red,
the baseline's own rate practically none, and a rate at the upper end of its
interval (0.8 %) about one night in 300. It also
asserts, on every graph, that the guard's second candidate source finds the
duplicate. The rate goes to the log and the job summary; a red job opens the
issue below. The rate belongs to the fixture's geometry (exact ties, an island
of identical rows), not to a store, so a red night asks what changed in the
search: pgvector, the index's `m` and `ef_construction`, the iterative scan
(at window 40 the duplicate lies behind a crowd of 300 nearer rows). That the
batch sets its own window is a per-PR test
(`TestGuardBatchEfSearchIsTransactionLocal`). A change that is meant to move
the rate measures the baseline again (`missRateBaseline`, with at least the
graphs it names now):

```bash
cd go && CTX_GUARD_MISS_RATE_GRAPHS=40 CTX_GUARD_MISS_RATE_WORKERS=4 go test -tags=integration -count=1 -v -timeout 60m -run '^TestGuardIndexMissRate$' ./internal/guard/
```

**A red nightly opens an issue.** The last job of `ci.yml`, `nightly-report`,
waits for every job of a scheduled run and runs
`.github/scripts/nightly-report.sh`: when one of them failed or was cancelled
(a job that ran out of its time), it opens one issue titled "Nightly CI run is
red" with the label `nightly-red`, naming the red jobs and linking the run,
and assigns it to both maintainers — or, while such an issue is open, adds a
comment to the oldest one, so a red streak stays one issue; when every job is
green again it closes every such issue with a comment that links the green
run. It finds its issue by label and exact title in the REST list of open
issues (not the search index, which can lag behind an issue opened moments
before), and writes nothing when that read fails; an assignment that fails
leaves the issue and a warning. Only that job may write (`issues: write`),
only on a schedule run in this repository (not on a fork); a dispatch runs it
read-only and writes what it would do to the job summary. The label is created
on the first red run. `bash .github/scripts/nightly-report.test.sh` checks the
script's decisions against a stubbed `gh` over consecutive nights, and that
the job waits for every job a schedule runs (the `lint` job runs it; locally
`TMPDIR` must allow executables). GitHub disables a scheduled workflow of a
public repository after 60 days without activity in the repository; then
there is no nightly run and no report until the workflow is enabled again in
the Actions tab.

The two images differ in more than their versions, and plan and cost pins see
the difference:

| | `timescale/timescaledb-ha:pg18.6-ts2.31.0-r598.1` (CI) | `pgvector-timescaledb:pg18` (production) |
|---|---|---|
| Versions | PostgreSQL 18.6, TimescaleDB 2.31.0, pgvector 0.8.7 (pinned since 2026-12-16: `defaultImage` in `internal/testdb`, `TESTDB_IMAGE` with its digest in `ci.yml`; move both with `db-image/`) | PostgreSQL 18.6, TimescaleDB 2.31.0 (`db-image/Dockerfile` pins the base image by digest and the TimescaleDB packages by version) |
| Planner inputs | set by `timescaledb-tune` at start, sized from the `TS_TUNE_MEMORY=2GB` and `TS_TUNE_NUM_CPUS=2` that `testdb` passes (so they do not follow the host): `work_mem` 32 MB, `effective_cache_size` 1.5 GB, `max_parallel_workers_per_gather` 1; its `random_page_cost` 1.1 is overridden to 4 by `testdb` (below) | PostgreSQL's defaults: `random_page_cost` 4, `work_mem` 4 MB, `effective_cache_size` 4 GB, `max_parallel_workers_per_gather` 2 |
| JIT | not available (`pg_jit_available()` is false), `jit = off` | available, `jit = on` |
| Collation of the cluster | `C.UTF-8` | `en_US.utf8` |

A deployment prices pages with `random_page_cost` 4 unless its operator set
another value. Every container `testdb` starts, on either image, runs with
`-c random_page_cost=4` (`testdb.DeploymentRandomPageCost`; the command line
wins over the CI image's `postgresql.conf`), so a test that sets no value of
its own plans with a deployment's page cost in the per-PR jobs and in the
nightly job on the production image alike (issue #514: the per-PR jobs used to
run at the CI image's 1.1, where two cost pins and a plan pin that failed at 4
passed in every pull request). A schedule or dispatch run of
`integration-tests` sets `PGOPTIONS='-c random_page_cost=1.1'`, so every night
also runs the whole suite at 1.1, the value an operator tuning for SSD storage
sets. The other planner inputs in the table still differ. Three tests need JIT and skip on the CI image:
`TestMigration177_JitOfAFirstCallDoesNotStick`,
`TestTransitionTablePlansDoNotKeepJit` and
`TestMigration180ReplansABackendThatKeptJit`. A plan or cost pin that fails on
one image only: run it on the other image, and on either at the other page
cost, through `PGOPTIONS` (pgx reads it for every connection the test binary
opens and the server takes it over its command line; the test's own `SET`s
and a `testdb.WithRandomPageCost` pool still win):

```bash
cd go && CTX_TEST_PG_IMAGE=pgvector-timescaledb:pg18 go test -tags=integration -p 1 -count=1 -run '<test>' ./internal/store/
cd go && PGOPTIONS='-c random_page_cost=1.1' go test -tags=integration -p 1 -count=1 -run '<test>' ./internal/store/
```

A result that follows the setting on both images is not tied to an image: the
setting decides it, and a deployment on the default gets the result of 4.

A pin whose plan depends on `random_page_cost` states its assertions under
both values, not only the container's 4: an operator who tunes for SSD storage
sets 1.1, and that is the plan such a deployment gets. `testdb.RandomPageCosts`
lists 1.1 and 4, and `testdb.WithRandomPageCost(t, pool, value)` returns a pool
on the test's database whose every connection plans with that value (a startup
parameter of the connection, so it holds for prepared statements and their
generic plans, survives `RESET`, and wins over `PGOPTIONS`).
`TestBlockCounts_StatsCostIndependentOfCorpus`,
`TestEmbedExcludedTenantEntryCostBothDirections` and
`TestEmbedExcludedStaleCostAgainstForeignStale` run that way (issues #512,
#513: at 4 the oldest/newest entry of `GetStats` walked `idx_context_created`,
and the reconcile's batches `context_blocks_pkey`, `idx_context_scope` and
`idx_embedding_pending`, instead of the scope's range of their indexes), so
they are red on either image when a statement takes such a plan under one of
the two values. The two embed-excluded pins replay a statement that ran in a
transaction under that transaction's `SET LOCAL` settings, and a statement
trigger checks that the settings were in effect when the batch ran. A pin that
compares two plans forces each of them instead: `TestVW4TrigramInnerTiebreak`
(`internal/rrf`) runs the trigram arm of the installed `ctx_rrf` once on the
GiST index (sequential scans, bitmap scans and explicit sorts off) and once on
a sequential scan, under both values — on its 72 rows the planner left to
itself takes a sequential scan at 4 and the GiST index at 1.1.

### Gates by impact (`go/gates.sh`)

Most changes touch one package, yet the complete local list (build, vet, `-short`
with and without `-race`, integration, Python conformance, lint, deadcode) costs
about 17 minutes, and the measurement gates of a hardening round another 20–25.
`go/gates.sh` selects the gates from the diff against the merge base with
`origin/root` (`--base <ref>`; the working tree and untracked files count). The
categories stay where they are — build tags, `-short`, env-gated measurement
tests, packages; the script only chooses among them.

```bash
bash go/gates.sh explain              # what wave would run for this diff, and why, and how many integration packages would start at once now — runs nothing but git, go list and that reading of the host
bash go/gates.sh quick                # build + vet -tags=integration; lint and -short of the touched packages and their reverse dependents
bash go/gates.sh wave                 # quick + -race of the touched packages and their direct importers + integration + trigger extras
bash go/gates.sh wave --final         # before the PR: fuzzer 300 s, the full heap-gate matrix, both deadcode ratchets
bash go/gates.sh full                 # the complete local list, united with whatever wave selects (every stage is a subset)
bash go/gates.sh mutant m.json '^TestX$' [./internal/oai/] [--race]   # one go test -overlay mutant against the tests that must catch it
```

| Stage | Runs |
|---|---|
| `quick` | `go build ./...`, `go vet -tags=integration ./...`, golangci-lint on the touched packages, `go test -short` on the touched packages plus every package whose test binary depends on one of them (`go list -test -deps`, transitive) |
| `wave` | `quick` + `go test -short -race` on the touched packages and their direct importers + integration of the touched packages and the trigger rows — each package its own `go test -tags=integration -p 1` (no `-short`, so it also runs the package's non-short tests), side by side as far as the host has room ([below](#integration-packages-side-by-side)) + the trigger extras; a package that runs in this integration step leaves the `-short` step, since the integration run executes all of its tests (the tree has no `!integration` file and no test that runs only under `-short`) |
| `full` | build, vet, `-short ./...`, `-short -race ./...`, integration of `internal/oai`, `internal/config`, `cmd/ctxd`, `internal/handler` plus the wave set, Python conformance over the whole package, differential + fuzzer 300 s, the heap gates, the chat CPU gates `-count=20`, golangci-lint (CI form over the tree and the pre-commit form), both deadcode ratchets, a census of numeric literals added to production files |

Trigger table (path → extra gate; applies to non-test files):

| Path | Extra gate |
|---|---|
| `internal/oai/{parse,jsonkeys}*.go` | chat differential + fuzzer `FuzzChatParseDifferential` (60 s, 300 s with `--final`) |
| `internal/oai/{jsonkeys,embeddings_parse}*.go` | embeddings differential + fuzzer `FuzzEmbedParseDifferential` once they exist in the tree |
| `internal/oai/chat*.go`, `internal/oai/budget.go` | chat heap gate `TestChatParseHeapGate`, one process per form (`CTX_FOLGEP_FORM`: every label of the form switch in `chat_parse_mem_test.go`, each also as `_pub` — the public alias runs the sensitivity scan; n = 1 and 10 under `GOMEMLIMIT=200MiB`; `--final` adds no limit, body logging, 80 × 1 MiB and the sizes 20 100 / 65 600 / 262 144 B with and without body logging; `CTX_GATES_HEAP_FORMS` narrows the list), chat CPU gates `-count=20` |
| `internal/oai/embed*.go` | embeddings heap gate `TestEmbedScanHeapGate` once it exists in the tree |
| `internal/oai/{chat_stream,rewrite,relay,sse}*.go`, `internal/llm/{stream,passthrough}*.go`, `internal/oai/budget.go` | stream heap gates `streamheap` (FOLGE-S, `folge_s_frame_test.go`): work per relayed frame ≤ 2 × the frame, the non-streamed answer at `max_response_bytes`, HeapInuse with 1-/4-MiB frames, the live heap of n concurrent streams — each heap case in a child process under `GOMEMLIMIT=200MiB`; once per `wave`, three times under `--final` |
| `internal/oai/*.go`, `cmd/ctxd/*.go`, `docs/api.md`, `go/conformance/**` | Python conformance (`-tags=pyconformance`; in `wave` only `TestConformancePython*`, the rest of the package runs in its integration step); `internal/oai/*.go` also integration of `cmd/ctxd` (it mounts `/v1`); `go/conformance/**` also `-short` of `internal/oai` (the Go half reads the same excerpts) |
| `*.sh` in the repository root, `.env.example` | `-short` of `internal/config` (its tests glob the scripts and pin the template) |
| `web/src/lib/api/__fixtures__/**` | `-short` of `internal/cli` (the kanban view reads the board fixture) |
| `internal/handler/**`, `internal/store/**`, `migrations/**` | integration of `internal/handler` and `internal/store` |
| `internal/dispatch/**` | integration of `internal/dispatch` |
| `internal/config/**` | integration of `internal/config` and `cmd/ctxd` |
| `web/**` | `bun run check` + vitest; Playwright stays in CI's pinned container |

Further rules: when only `_test.go` files changed, `wave` runs `quick` without
`-race` and without extras — except that a changed test file which is
integration-tagged or skips parts under `-short` adds its package's integration
run, a race-tagged one adds its package to the `-race` step, and one that defines
a measurement gate (heap, CPU, differential, conformance) adds that gate, since
otherwise nothing would execute it. A non-Go file inside a package directory
(testdata, fuzz seeds, embedded files, migrations) counts as a change of the
nearest enclosing package — testdata as a test-only change; any other changed
non-Go file selects the packages whose tests name it by an exact path literal
(`"../../../docker-compose.yml"`, `"test.sh"`, `"../../migrations/…"`). Source-census
tests — tests that walk or parse the source files of other packages without
importing them (wire-site, marker, call-site and env-name fences) — have no
import edge to follow, so every Go change runs them in a `census-tests` step
(`-run` limited to the test functions of those files). The `-short`/`-race` sets
come from the untagged package graph; a package that exists only under
`-tags=integration` (`internal/testdb`, `internal/handler/v1door`) moves to the
integration step, and when it is the touched one, its importers' integration
suites run. `go.mod`, `go.sum` or a directory `go list` does not know select
every package (lint over the whole tree, and the script says to run `full`). Every stage
ends with one line `gates: stufe=… pakete=N gates=[…] ausgelassen=[… with reason]`;
the exit code is the first red tier (1 quick, 2 wave, 3 full; 4/5 for `mutant`; 6
when an integration package found no room on the host, see below),
and a red tier stops the run unless `--keep-going`. A step whose tool is missing
is red: without `deadcode`, `uv` (the Python half), `shellcheck` (`selfcheck`),
`seq` (`streamheap`) or `bun` its console line (for `deadcode` only while `CI` is unset) ends with `… not on PATH`. A missing tool of the selection
itself (`awk`, `sort`, …) ends the run with 64 before any step. Logs go to
`${CTX_GATES_LOG:-$TMPDIR/gates}`. The local `-race` and integration runs use a
60 m timeout (a loaded dev host); CI's unit job allows 12 m per test binary (18 m at night), and
the race step warns when a package took longer than that.

**When `full`:** before a release, when `go.mod` changes, or when you want the
complete list for a reason the trigger table does not know. It is the template,
not a duty: **CI stays the authority** — every PR runs the whole matrix, the
nightly runs the unit tests with `-race -covermode=atomic`, and the script never
touches `ci.yml`. The Python conformance, the fuzzer, the heap gates and the CPU
gates `-count=20` are local measurement steps; no pull request runs the Python half, the nightly does.

**Shared build cache.** `GOCACHE` defaults to `<main checkout>/.gotmp/gocache-shared`
when unset, so a new worktree does not build cold. The lint cache stays per
worktree (`<worktree>/.gotmp/glci-gates`): a shared golangci-lint cache gets
poisoned by parallel worktrees (phantom issues pointing at deleted trees — the
reason `.hooks/pre-commit` keeps its own). The script adds `-trimpath` to `GOFLAGS`
(`CTX_GATES_TRIMPATH=0` leaves it out): without it the compile action ID of every
package of the module contains its directory, and a second worktree recompiles
the whole module — measured (FOLGE-T): cold `go build ./... && go vet
-tags=integration ./...` 61.7 s, a second checkout against the warm cache 21.9 s
without `-trimpath` and 2.4 s with it. Tests must therefore not derive source
paths from `runtime.Caller`; `go test` runs a test binary in its package
directory, so relative paths work in both forms. `GOTMPDIR` and `TMPDIR` stay per
wave (default `<worktree>/.gotmp/gates/`; `/tmp` is noexec on the dev host).

#### A package in parts (CI only)

When the integration tests of one package near the shard's package budget (`go
test -timeout`), `ci.yml` runs the shard in parts instead of raising it: each
part is a job with a runner, a database container and a budget of its own.
`handler`, `store`, `guard`, `events` and `oai` run that way (`handler-1`,
`handler-2`, …); how many parts each has is in `.github/scripts/test-parts.sh`.
Which test runs in which part follows from the seconds in
`.github/scripts/test-parts.seconds`: the slowest first, each into the part with
the least so far. A test without a row there counts as much as the average of
those without one, so every part grows with the package, and a new test always
has a part. The job `Integration Tests (handler)` is the required check: it is
green when every part passed and every test that `go test -list` names ran in
exactly one of them; its log has the seconds of each part. Locally a part is

```bash
cd go && go test -tags=integration -list . ./internal/handler/... > /var/tmp/handler.log
go test -tags=integration -p 1 -count=1 "$(bash ../.github/scripts/test-parts.sh flags handler-1 /var/tmp/handler.log)" ./internal/handler/...
```

The nightly jobs on the production image run in parts by the same script, with
numbers and rows of their own (`production-store` and so on), because tests that
skip on the CI image take minutes there. Its shards are in
`.github/scripts/production-image.sh`, which makes the matrix from both.

The last step of every integration job, on either image, "The time against the
package budget", says how much of its budget a package took, and how fast the
runner was: how many times its recorded seconds a test took, the median over the
tests with a row in `test-parts.seconds`. For the parts of `store` that was
between 0.69 and 1.65 in 27 runs (25 to 31 December 2026). So there are two
questions, each an annotation of the run with a title of its own, and in the
nightly run either is red, so the issue of the red nightly opens:

- **"… is past half of its time budget": has the package grown?** Its seconds
  count without the speed of the runner, divided by that median. A test without a
  row is no part of the median, so a new test counts in full, and one test that
  got slow does not move it. With fewer than three such tests in the log (a shard
  without a record has none) there is no median worth the name: the seconds count
  as they are, and the log says so. The annotation names the tests that are slower
  than recorded.
- **"… is near its time limit": did this run come near the `-timeout`?** Its
  seconds count as they are. Near is the budget divided by the speed of the
  slowest runner measured so far, the largest row
  `Slowest` in `test-parts.seconds`: a package that takes so long on a usual
  runner runs into the `-timeout` on that one. With 1.65 that is 545 of 900 s.
  `record` (step 2 below) measures it again from the runs it reads, and a larger
  row that is there stays (delete it to measure it anew).

If every test of a package gets slower by the same factor, that looks like a slow
runner in each part. The parts have a runner each, so the job behind them (step
"The time of the parts together against their budgets") adds their plain seconds
up: past half of their budgets together the shard has grown, "… is past half of
its time budget in all its parts". One kind of growth only the second question
sees: most of the recorded tests of one part slower by the same factor, and the
other parts as before.

What to do, in this order:

1. A test that got much slower than its record has a cause, in the test or in what
   it tests. Find that first. One cause is neither: a database that several tests
   share (`testdb.SetupSeededTestDB`) is built once in every part that runs one of
   them, and the first of them there has its seconds. After another cut that is
   another test, with a small record or none.
2. One part takes much longer than the others: the record is old. Write it anew
   from the runs of root since the change that made it old, and commit it. With
   fewer than three runs the median follows one of their runners, so wait for the
   third. (The limit of 1000 is all that GitHub lists.)

   ```bash
   since=2026-12-31 # the day of that change
   runs=$(mktemp -d /var/tmp/parts.XXXXXX)
   gh run list --workflow ci.yml --branch root --event push --status success --created ">=$since" --limit 1000 --json databaseId --jq '.[].databaseId' |
     xargs -I{} gh run download {} --pattern 'integration-tests-*' --dir "$runs/{}"
   bash .github/scripts/test-parts.sh record "$runs"/*
   ```

   For the rows of the production image take `--event schedule` without
   `--status success`, and `--pattern 'integration-tests-production-*'`: a night
   that is red for its time alone has the seconds that are needed, and `record`
   leaves out a run in which a part has none. A shard near its time limit that has
   not grown past half needs one more part (step 3), not a new record.
3. All parts take about as long without the speed of their runners, or the parts
   together are past half: one more part. That is a number in
   `test-parts.sh` plus a row (`part: true`) in the matrix of `integration-tests`;
   `.github/scripts/test-parts.test.sh` (lint job) fails when the two differ. For
   the production image it is the number alone.

#### Integration packages side by side

The integration step runs every selected package as its own
`go test -tags=integration -count=1 -p 1 -timeout 60m` process — own log
(`<log>/integ/<package>.log`), own `GOTMPDIR` and `TMPDIR`, own exit code —
longest first (a ranking kept in the script, taken from the integration jobs of
CI; unranked packages start last), and starts a package only when the host has
room for it, **measured right before that start**, not once per run:

- A **slot** is one package: its `go test` process plus the PostgreSQL container
  its test binary starts. Separate processes share nothing (own testcontainers
  session and reaper, random container names and ports, databases per container).
- **Memory:** `MemAvailable − reserve − reserved` must hold the slot's budget.
  **Disk:** the free space of the file system Docker keeps its writable layers on
  (`docker info` → `DockerRootDir`, `/` with a note when `docker info` names
  none; the containers' `PGDATA` lives in the writable layer)
  `− reserve − reserved` must hold the slot's disk budget. **CPU:**
  `(cores − load1 − reserved cores) / cores per slot ≥ 1`.
- **Reserved** means the budgets of every live slot on the host — this run's and
  every other `gates.sh` run's, since several build agents run gates on the same
  host at once. A host-wide ledger (`/run/lock/ctx-gates`, one file per slot)
  keeps them; each start decision — remove dead entries, measure, decide, write
  the new entry — happens under one `flock`, so two runs that start at the same
  moment cannot both spend the last room (a check that only saw the host would
  let both start: a container that just started has not used anything yet). An
  entry lives as long as its `go test` process (pid plus start time, so a reused
  pid does not count); a run that dies leaves nothing that blocks others. A
  ledger lock that cannot be opened or taken within 30 s counts as no room.
  Without `flock` or `/proc/meminfo` (not Linux) the step runs one package at a
  time without a room check, as before, and says so.
- Memory and disk of a slot stay reserved for its whole life, even where
  `MemAvailable` already shows part of it: a container reaches its peak late (the
  large seeds), and overcommitting either ends in an OOM kill or a full disk.
  CPU overcommit only slows down, and load1 shows a running slot by itself, so a
  slot's cores count only with the part load1 cannot show yet — `e^(−age/60 s)`,
  load1's time constant.
- The load bounds **parallelism only**: the first package of a run needs memory
  and disk room, not CPU room. When room is left for one package only, the step
  runs serially, and its log and the console name the bound that decided, with
  the numbers (`bound=mem`, `bound=cpu`, `bound=mem+cpu`, …).
- When not even one package fits (below a reserve), the step waits, says so on
  the console once a minute, and after `CTX_GATES_ROOM_WAIT` gives up: the
  packages it could not start are listed as `not started (no room)`, the run goes
  on with its other steps, the summary line carries `kein-platz=[…]`, and the
  exit code is **6** unless a step was red. No room is never reported as green
  or as red.
- The step log (`NN-integration.log`) stays the whole view: the package list,
  every package's output as it ends (its `ok`/`FAIL` lines included), and one
  line per package with rc, time and log path. The console shows starts, waits
  and results as they happen. `explain` prints what would start right now.
- `go/gates_test.sh` checks the slot arithmetic for every bound, the start order,
  the ledger (foreign reservations, dead entries, two simultaneous decisions) and
  the step end to end with a fake `go` — no test container, about half a minute; and
  the warning about a package that takes longer under `-race` than CI allows, whose
  limits it reads from the unit job in `ci.yml` by name (`PKG_TIMEOUT_PUSH`,
  `PKG_TIMEOUT_NIGHTLY`); and that a step without its tool is red. The `selfcheck`
  step runs it whenever `go/gates.sh`, the test or `ci.yml` changes, after
  `shellcheck` on both scripts.

| Variable | Default | Meaning |
|---|---|---|
| `CTX_GATES_SERIAL` | `0` | `1` runs one package at a time; the room check before each start stays |
| `CTX_GATES_SLOT_MEM_MB` | `3072` | memory per slot of a measured package (`internal/handler`, `internal/events`, `internal/store`) |
| `CTX_GATES_SLOT_MEM_UNMEASURED_MB` | `5120` | memory per slot of any other package |
| `CTX_GATES_MEM_RESERVE_MB` | `8192` | `MemAvailable` never planned |
| `CTX_GATES_SLOT_DISK_GB` | `3` | disk per slot |
| `CTX_GATES_DISK_RESERVE_GB` | `120` | free disk on the Docker file system never planned |
| `CTX_GATES_SLOT_CPU` | `2` | cores per slot |
| `CTX_GATES_ROOM_WAIT` | `1800` | seconds to wait when not even one package fits (the longest measured package took 770 s), then exit 6 |
| `CTX_GATES_SLOTS` | `/run/lock/ctx-gates` | the ledger directory (tmpfs: a reboot ends every slot); used only when it is a real directory of this user or root that nobody else can write to, otherwise `$XDG_RUNTIME_DIR/ctx-gates` (without that variable `~/.cache/ctx-gates`), held to the same check — then only this user's runs see each other; when neither is usable the step runs one package at a time and says so |

Where the starting values come from — a measurement on the 12-core, 64 GB build
host (2026-11-17, one sample per configuration under foreign load, load1 3.8–8.4
on average): `internal/handler`, `internal/events` and `internal/store` took
1918 s one after the other and 754 s as three processes at once, all green. Per
package the container's `memory.peak` was 1518–2066 MB (2443 MB with an 814 MB
database), page cache included — the container cgroup has no limit and up to
780 MB of it were dirty — plus at most 508 MB for `go test`, the build and the
test binary: 3 GB per slot. Packages without a measurement get the spread of the
measured peaks on top (× 1.6): 5 GB. The writable layer reached 2650 MB at most
(`pg_wal` stays at `max_wal_size`, 1 GB): 3 GB. A test container computes 1.0
cores at the median and 2.0 at p99 (`max_parallel_workers=2`): 2 cores per slot,
hence `floor((cores − load1) / 2)`. During one package `MemAvailable` swung by
7.6 GB from foreign load alone; the 8 GB reserve covers that swing once — a
slot budget is itself about three times what a container holds outside the page
cache (0.95 GB of 3 GB), and with a reserve of twice the swing a host with
18–20 GB available started no unmeasured package at all (observed while this
was built: the step waited out its deadline and ended with exit 6). Three
packages at once lowered `MemAvailable` by 4.4 GB and slowed the short tests by
1–13 %.

CI is unchanged: `ci.yml` runs `-p 1` per shard (2 cores, 7 GB). A caller that
caps `gates.sh` with `systemd-run --scope -p MemoryMax=…` caps every `go test`
process, build and test binary of the parallel step together, but not the
PostgreSQL containers — they are children of the Docker daemon, outside the
scope, which is why the step measures the host instead of the scope.

`eval.sh` fires every query **twice**: an unscored warm-up pass, then the scored
pass. That is the old "run it twice, score run 2" rule moved into the script, and
it roughly doubles the runtime (~6-10 min instead of ~3-5). `--no-warmup` gets the
single pass back for quick development runs — expect cold-start noise in it.

The five `R` cases are labelled **search-endpt** in the report because they measure
`/api/search` (`store.SearchBlocks`), **not** `ctx_rrf`. Only the synthesis cases
(`/api/query`) exercise the 4-Way RRF. The JSON keys stay `retrieval` / `R0x` — the
baseline compares on them.

#### What a run records about the corpus

Every result file carries the census of the corpus the run measured against:
`by_block_type` (block count per **retrievable** type) and `population` (their sum,
the number a pass rate is a rate *of*). `total_blocks` alone cannot separate a real
retrieval regression from a corpus that grew a new retrievable type. The census comes
from one extra read — the admin-gated drift section of the `stats` action — taken with
`CTX_ADMIN_KEY` from `.env` if it is set, otherwise with the harness key. It is
optional in every sense: without admin rights `by_block_type` is `null`, the reason
stands in `census_source`, and the eval run is unaffected.

#### `--update-baseline` leaves a record

Before it copies the result file over `.eval-baseline.json`, the script writes
`.eval-baseline.diff` next to it: both run timestamps, the `summary` delta, pass/total
per category, the **list of test cases whose verdict flipped** in either direction, and
the census delta. With no previous baseline the file holds the single line
`no previous baseline`. Moving a gate is allowed; moving it without a trace is not —
paste the diff into the commit that moves the baseline.

#### Test categories

A test ID's first letter selects its category, and the registry that maps the two lives
**once**, in `EVAL_CATEGORIES` at the top of `eval.sh` — the summary table, the results
JSON and the 15-pp per-category regression threshold all read it from there. An ID
whose prefix is not registered counts into no category and is watched by no threshold,
so a new case class means a new registry entry first. `G` (`derived`) is registered and
**deliberately has no cases yet**; the regression check lists it under `EMPTY
CATEGORIES` rather than letting a category with nothing in it read as one that passed.

#### A request without an answer is no measurement

`eval.sh` and `eval-temporal.sh` send every request through `eval_api_call`
(`scripts/lib/eval-api.sh`), which keeps the HTTP status. A request got an answer when
curl ended without error, the status is 2xx and the body is a JSON object with
`success:true`; anything else is counted by its class — `connection`, `timeout`,
`http_401_403`, `http_5xx`, `http_other`, `bad_body` (a 2xx with another body, e.g.
`success:false` after the query keepalive committed the status). HTTP 401 stops either
script at once, naming `CONTEXT_API_KEY_PRIVATE`, before anything is written.

In `eval.sh` a test without an answer is `NOT_MEASURED`: neither a pass nor a fail,
whatever the case expects — a negative case or the expectation-free `T04` no longer
passes on a server that answered 500. It enters no rate, count or latency; the results
file carries `verdict: "NOT_MEASURED"` and the class (`no_answer`) on the test, and a
top-level `not_measured` (`count`, `by_class`, `by_category`; `by_category` and `summary`
count the measured tests, `summary.total` all of them). A baseline written before this
field stays readable. Exit status: `0` all answered and passed, `1` all answered with a
failure or regression — or the run stopped without writing anything (no answer in the
preflight, HTTP 401, no test answered: that is no measurement), `3` some tests got no
answer: the results are written, the baseline and its diff never, even with
`--update-baseline`, and the last line says why.

`eval-temporal.sh` marks such a row in the CSV column `no_answer` (with no
`target_found`, so a failure never reads as "not found"), analyses the answered rows and
says how many got none, and exits `1`; with no answer at all it writes nothing and exits
`1`. Its CSV goes to `.eval-results/eval-temporal-<ts>-<random>.csv` next to the script
(mode 0600; it names blocks of the store) or to the path `EVAL_TEMPORAL_RESULTS` names
(created mode 0600, an existing file keeps its mode; a path that cannot be written stops
the run before its first request) — no longer to a fixed path under `/tmp`.

`test.sh` sends every request through `eval_api_request`, the general form of the same
call (any method; the credential header on curl's stdin, off the process list; always a
`--max-time` — `/mcp` gets `MCP_TIMEOUT_S`, 30 s). Its answer is the endpoint's:
`success:true`, `ok:true` for `/api/synthesize/daily`, a JSON-RPC result without
`isError` for `/mcp`. A test that expects an answer and gets none fails and names the
class. A test whose promise is a refusal — `T01` (401), the 403 of `T20`/`T21`/`T24`,
`T22`'s unconfirmed downgrade (400), `T24`'s classify backend (422), `T19`'s two 404 —
checks the status and ctx's error body (a JSON object with a non-empty `error`, no
`success:true`): an empty reply, a 500 or a proxy's page is no refusal. The corpus gate
is the first request: without an answer (or without an integer `stats.total_blocks`)
the run stops before any test with exit `1`, naming `CONTEXT_API_KEY_PRIVATE` on a 401;
a SKIP stays for what the run documents as missing (fewer than 100 blocks, no
`--with-ollama`, no `ctx` CLI, no `uv`).

The script gates run without a ctx server, without `.env` and without firing a query at
a real one — `eval-noanswer_test.sh` runs copies of both harnesses against servers it
starts on 127.0.0.1 with a throwaway key (python3 and curl; `eval-temporal.sh` behind a
`docker` shim), `test-noanswer_test.sh` does the same for `test.sh` (shims for `docker`,
`ctx` and `uv`; the corpus gate, every test's first request, each follow-up step and
each refusal step answered empty, 500, 401 or `success:false` in turn; it stops before
the first run when `TMPDIR` is mounted `noexec`, where the shell would skip the shims and
run the real programs). `eval-instrument_test.sh` brings its golden inputs along
(`scripts/testdata/eval-results-golden*.json`, two results `eval.sh` wrote: one of the
current shape, one from before `not_measured`) instead of taking whatever lies in
`.eval-results/`, so its golden runs in CI too; `EVAL_GOLDEN_RESULTS` adds one more
result file to the check. The CI `lint` job runs these four and `eval-cyclic_test.sh`
(below):

```bash
bash eval-matcher_test.sh           # negative-case matcher contract
bash eval-instrument_test.sh        # census, baseline diff, category registry, golden results
bash eval-noanswer_test.sh          # eval.sh / eval-temporal.sh: no-answer classes, 401, exit 3, CSV
bash test-noanswer_test.sh          # test.sh: no-answer per test, refusal bodies, corpus gate, timeouts
```

`eval-cyclic.sh` counts a case without an answer — no connection, a timeout, an HTTP
error status, a body that is not a JSON object with `success:true` — in `n_errors`. Such
a case is neither a pass nor a miss: it enters no pass rate, overlap or mean, and
`per_bucket` counts it in its own `n_errors`.
A run in which no case got an answer is no measurement: it stops with exit 1 and writes
nothing, as do HTTP 401 (naming `CONTEXT_API_KEY_PRIVATE`), a redirect and a TLS
certificate that does not verify. A run in which some cases got none writes its results
and exits 1, and never writes a baseline. Its gate needs no ctx server and no `.env`: it
runs a copy of the script against servers it starts on 127.0.0.1, with a throwaway key
(python3 and openssl):

```bash
bash eval-cyclic_test.sh            # no-answer counting, 401, TLS advice, --help
```

MCP tool handlers return `Content[].text` (no structured output) — tested in `test.sh` T17/T18.

### Redaction & truncation marker register (`internal/redact`)

Every literal the pipeline writes **into** text it later reads back lives in
`internal/redact`, and nowhere else: `Redacted` (`[redacted]` — the cross-scope
replacement in `store.GuardList`), `Truncated` (`[... truncated]` —
`promptguard.Assemble` plus the synthesis and classify prompt builders) and
`Markers`, the case-folded negative list that `internal/derived` gate G4 rejects
a quote on.

`go test -short ./internal/redact/` walks every non-test `.go` file below `go/`
and goes red on any marker literal outside that package. It is AST-based, so a
marker *named in a comment* is not a finding — only string literals are. The
point is fail-closed-ness of a write-time gate: a writer that spells its own
marker out is a marker the reader does not know, and every quote carrying it
would pass G4 silently. Add a new marker to `redact` first; the register is what
the reader consumes.

### Model benchmark: ctx-goldbench

`ctx-goldbench` measures how well an arbitrary OpenAI-compatible model performs ctx's
LLM tasks — it replays the real pipeline system prompts (exported via per-package
`bench_exports.go` accessors, no behavioural change) against a candidate model, parses
the output with the real ctx parsers, and scores against 1127 anonymized gold cases from
the [ctx-bench](https://github.com/GottZ/ctx-bench) dataset repository (12 axes:
temporal extraction on block and query level,
keywords, tagging, title, dream links, recurrence, sensitivity classification,
cluster labeling, rerank judging, synthesis contract, query translation), plus prospective
variant axes — among them `links-decide` and `recurrence-decide`, the prefill-only decide
mode of the two dream classifiers (`dream.decide_mode`): one single-letter request per pair,
scored from the first token's top-logprobs through the production mapping (type gate and
hard cap included), so the axis measures exactly what the mode would write. Requires an
endpoint that reports `logprobs`; slots without them count as unparsed (`fallback_rate`).
The type gate there is the decide write gate of the settings
(`dream.decide_min_confidence_{link,supersedes,recurrent}`, [operations](operations.md#environment-variables)),
at its registry default unless `-write-gates '{"dream.decide_min_confidence_link":0.6}'`
names other values — the measurement for a model the defaults were not measured on,
without a code change; the report env stamps them as `write_gates`. The flag takes the
generating gates (`dream.min_confidence_<type>`) as well: the axes `links` and `recurrence`
keep their primary score on the parsed answer, without a gate, and name next to it what the
pipeline would write of the same answers at the gates (`link_score_gated`,
`link_precision_gated`, `link_recall_gated`, `accuracy_gated`), through the post-parse steps
of production: the confidence of a type-only link, the supersedes direction, the answer
filter, the gate of the type as written, the hard cap, and the checks of the write that two
blocks decide alone (a factual link of one category becomes topical, the supersedes and the
causal rule). What the write checks in the database (scope, archive, type policy, cycles) is
not in them.

```bash
cd go && go build ./cmd/ctx-goldbench
./ctx-goldbench -data ../bench/goldbench/data \
  -endpoint http://localhost:11434/v1 -trust full-trust -model <model> -axes all \
  -out report.json -md report.md      # -dry-run validates the dataset without HTTP
```

A case goes only to an endpoint whose trust admits its level, by the rule of every other
call of ctx. The endpoint is no backend row and a case no block, so the operator names
both: `-trust` (`full-trust`, `no-credentials`, `non-personal` or `public`; required
except with `-dry-run`) and `-sensitivity`, the level of the cases that carry no
`sensitivity` of their own (default `credentials`, what an unclassified block counts as;
the anonymized ctx-bench dataset is `public`). One case above it ends the run before the
first call. Up to 5.103.123 every case went to any endpoint.

A chat call goes only to the origin of `-endpoint` (scheme, host and port), by the
rule the ctx CLI holds `CTX_BASE_URL` to ([CLI reference](cli.md#cli-reference)) and
through the same code (`internal/clientkey`), with an API key and without one; the key
(`-api-key`, else `GOLDBENCH_API_KEY`) goes along as a bearer token. A redirect within
that origin is followed; one anywhere else — an `http` → `https` upgrade on the same
host included — is refused before it is sent, so neither the key nor the prompt leaves.
The one exception is a proxy the environment names: with `HTTP_PROXY` set and an
`http://` endpoint that is not loopback, the call goes to that proxy, key and prompt
included (Go's `ProxyFromEnvironment`; set `NO_PROXY` for the host, or use `https://`,
where the proxy relays only the encrypted tunnel).
The refusal stops the run, as in `ctx-armsweep`: every call goes to the same endpoint
and would be refused the same way, and scoring those cases 0 would report the
endpoint's configuration as the model's score. The run exits 1 with the refusal, which
names the case and the target (for an upgrade, also the `-endpoint` to use), and writes
no report; cases a `-dump-append` file already holds stay there for the resume. An
`-endpoint` without an `http` or `https` host fails every call before it is sent.
Before, a call without a key followed a redirect to any host, with the prompt on a 307
or 308, and a refused redirect scored its case 0 and counted in `transport_errors`.

`parse_rate` is a first-class metric on every axis: a model that cannot serve ctx's
output contracts is unfit for ctx regardless of content quality. Since metric v2
(`metric_version` in the report env stamp) the keyword/tagging axes score a
prediction-capped set-F1 (over-generation no longer inflates recall), cluster
labeling scores a constraint-gated token-F1 (the production label parser —
and therefore the bench — tolerates one markdown fence wrapping the whole
answer; the structural single-key contract still applies to the unwrapped
body), every axis carries a bootstrap 95%
confidence interval, and reports include token throughput (prompt/completion
tok/s) plus a `server_note` provenance field for the serving flags. Reports also
carry `fail_stats` (top-level and per axis): `context_errors` counts cases the
server rejected at its context limit, `truncated_outputs` counts cases whose
completion hit the max_tokens budget (`finish_reason: length`), and
`transport_errors` the remaining call failures — so a score drop caused by a
serving limit is distinguishable from genuine model weakness. For reasoning
models whose thinking tokens consume the answer budget, `-max-tokens-mult N`
scales every axis budget (stamped as `max_tokens_mult` in the env; such runs
are only comparable to runs with the same multiplier — the unscaled run stays
the ctx-fitness verdict). `-extra-body '<json>'` merges a JSON object into
every chat request (struct fields win) for engine-specific knobs the portable
API cannot carry — thinking switches via `chat_template_kwargs`, `top_k` or
penalty samplers on vLLM; the object is stamped into the report env as
`extra_body`. `-temperature-override N` replaces the per-axis pipeline
temperatures with a fixed value (stamped as `temp_override`) — a declared
mock-fidelity deviation for "model-card-pure" runs that measure the model
under its recommended samplers instead of the ctx pipeline contracts.
Thinking models are carried structurally: `<think>…</think>` blocks are
stripped client-side before parsing (counted as `think_stripped` per axis and
in `fail_stats` — no axis contract legitimately contains think tags), and
`usage.completion_tokens_details.reasoning_tokens` is aggregated into the
throughput block as `reasoning_tokens` where the server reports it, so the
reasoning tax is measured instead of inferred from truncations. Dataset card,
axis table and anonymization method: [github.com/GottZ/ctx-bench](https://github.com/GottZ/ctx-bench).

The scoring primitives themselves live in `internal/evalscore` — micro-F1,
token-F1, nDCG@k, the aggregation helpers, the `pg_trgm` similarity
reimplementation and the seeded percentile bootstrap CI — so a second
evaluation harness scores against the same kernels instead of forking them;
`internal/goldbench` delegates to them and keeps only the metrics tied to a
ctx axis contract (the keyword/tagging prediction cap and substring match).
The package also carries the paired statistics an A/B comparison needs:
`McNemar` (exact binomial, the `b/c/discordant/net/p` table) and
`PairedDiffCI` (the bootstrap CI of a per-case difference vector, with the
confidence level as an explicit parameter, so a multiplicity correction
travels with the comparison instead of being baked into the estimator).
Retrieval rankings are scored through `RecallAtK`, `MRRAtK`, `HitAtK` and
`NDCGRanked`, which take an ORDERED LIST OF IDS rather than the score vector
plus positional labels `NDCGBinary` takes — both shapes exist because
converting between them at every call site is where a metric quietly turns into
a different metric. All four return 0 for "no labels" and "no ranking" rather
than NaN: a slice mean is taken over these values, and one NaN would erase a
whole column of a report instead of costing one case.

Two further ranking metrics cover what those four cannot see. In a corpus that
keeps derived blocks (catalogue, insight) next to the sources they were built
from, a derived block can push its own source blocks out of the top-k without
Recall or nDCG moving, because both sides of that trade are relevant.
`SRecallAtK` (subtopic recall) therefore counts covered FACETS instead of
covered documents, and `AlphaNDCG` discounts a facet that an earlier position
already served by `(1−α)` per repeat — `AlphaNDCGDefault` is 0.5, a constant
rather than a config key, because a metric whose parameter moves between two
reports compares nothing. A facet is whatever the caller declares; for ctx it
is a gold block of the source set, and a derived block covers exactly the
facets of its `source_block_ids`. α-nDCG is normalised against a GREEDY ideal
ranking — choosing the true ideal is NP-hard — and the result is deliberately
not clamped to 1, because the greedy ideal is a lower bound and a clamp would
report exactly the case worth looking at as a perfect score. The normaliser
depends on the judgements, k and α only, never on the ranking, so a
base/condition comparison stays sound regardless.

`-dump-outputs <path>` writes every raw model answer as JSONL
(`{axis,id,outputs}`) before any parsing — the substrate for offline
re-scoring (judge-based or retrieval-functional evaluation) without repeating
the serving run. Since dump v2 every line additionally carries the full
prompt transcript and per-request attribution — `system`, `user`, `params`
(the *effective* sampling options after `-max-tokens-mult` /
`-temperature-override`) and `usage` (`prompt`, `completion`, `reasoning`,
`finish`, `think_stripped`, `err`), all indexed in parallel to `outputs`
(one slot per chat request; the sensitivity axis has two) — plus an
optional `gen` engine stamp passed via
`-gen-stamp '{"engine":…,"engine_version":…,"image":…,"template_sha256":…}'`.
`outputs` stays a flat `[]string` (sample 0 per request, post client-side
`<think>` strip), so v1 readers keep working unchanged; the file is created
`0600` because the prompts carry corpus content. The dump path is validated
(opened `O_NOFOLLOW`, chmod `0600`) *before* the serving run starts, so a
symlinked path or a foreign-owned file fails immediately, not after hours of
GPU time.

`-dump-append` (with `-dump-outputs` **and** `-gen-stamp`, both mandatory)
switches the dump from end-of-run to **incremental**: every finished case is
written immediately (mutex-serialized `O_APPEND` line, flushed per case,
`fsync` on close; a case with a transport error or an aborted call is *not*
written), and before the run the existing file is read into a done-set —
cases already present (`axis`,`id`) with a *complete* record (every slot has
an output, no `usage.err`) are neither re-called nor re-written, their
outputs and usage feed the report (scores and fail_stats equal a full run;
`env.resumed_cases` / `env.executed_cases` mark the report, and
`throughput` measures only the executed rest). Resuming after an abort
(Ctrl-C, `kill -9`, ENOSPC) is the identical invocation; a second full run
makes zero calls. Failed records in legacy (end-of-run) dumps do not count as
done — they are re-run and a later complete record wins; two *complete*
records for one `(axis,id)` are refused. Stamp-resume gate: every line of the
existing file must carry the same `gen` stamp as the live `-gen-stamp`
(`engine`, `engine_version`, `image`, `template_sha256`, `model`) — a
mismatch aborts instead of silently mixing two distributions in one corpus
file; put everything that defines the distribution (model/target/quant,
template) into the stamp. One torn last line (abort mid-write, no trailing
newline) is tolerated and truncated before appending; any other parse error,
lines without `axis`/`id`, or a mismatching slot count are refused (the
resume never guesses). The file is `flock`ed exclusively — a second driver on
the same file fails instead of writing duplicates. A sink write error
(ENOSPC/EIO) cancels the run immediately (`ErrDumpWrite`); the current case
is simply re-run on resume. `-dry-run` never writes (and is rejected together
with `-dump-append`). Use this for corpus generation (design 02, KW3); the
plain `-dump-outputs` path is unchanged (truncate + end-of-run write).

`-samples N` (1–64, default 1) asks for N samples per chat request: sample
0 is the unchanged request (client seed — bit-compatible with every previous
run), sample s>0 carries `seed+s` on the wire (`SamplingOpts.Seed`, new);
requests at temperature 0 are issued only once (deterministic — further
samples would be duplicates). `outputs`/`usage` and the whole report stay
sample 0 (a `-samples 8` run is score-identical to `-samples 1`, only the
call count and throughput grow); all samples land in the dump as
`samples`/`samples_usage` matrices `[request][sample]` (including sample 0,
omitted for `-samples 1`). Sampling runs at pipeline temperatures —
`-temperature-override` together with `-samples >1` is refused (a corpus with
a forced temperature is a different distribution); `-samples >1` also
requires `-dump-outputs` (the samples live only there), `-seed >= 0` and no
`seed` key in `-extra-body`. `env.samples` stamps k on the report, `params`
carries the sample-0 seed when k>1, and `fail_stats.sample_errors` counts
cases whose extra sample failed. With `-dump-append` a case is only written
once every sample succeeded (a failed extra sample makes the case incomplete
and it is re-run on resume; remaining slots of such a case are skipped), and
the file must carry the same k as the run (k-gate: a k=3 file resumed with
`-samples 8` aborts instead of mixing).

`-spec-config '<json>'` stamps structured speculative-decoding provenance
into the report env (`env.spec`: `algorithm`, `drafter_path`,
`drafter_sha256`, `drafter_sha_verified`, `gamma`, `engine_build` — an image
*digest*, never a tag —, `target_quant`, `kv_cache_dtype`, `train_step`),
alongside the free-text `server_note`. Unknown fields are rejected. When
`drafter_path` exists locally, goldbench hashes the weights itself
(`model.safetensors`, or all `*.safetensors` shards in sorted order) and
refuses to start on a mismatch with a declared `drafter_sha256` (provenance
conflict — the stale copied hash of an automated training loop); a path that
does not exist keeps the declaration with `drafter_sha_verified: false`, an
existing path without weights is a hard error. Every non-dry run also stamps
`env.concurrency` (the worker count — τ and throughput are regime-dependent).
Reports without the flag carry no `spec`; only dry runs stay fully byte-stable.

`-parse-englog <file>` is a standalone mode (no bench run): it parses a saved
engine stdout log — vLLM (`SpecDecoding metrics:` interval lines + `Avg
generation throughput`) or SGLang (`Decode batch, … accept len`), auto-detected
— and prints a `SpecStats` JSON (`source: "log-parse"`, schema 1) with
normalized τ (tokens per verify step incl. the bonus token) and AR (accepted ÷
drafted draft tokens, no bonus), plus debug fields: `unweighted_line_mean` (the
plain per-line mean used by hand-made tables), `weighted_minus_unweighted`,
`line_tau_min/max`, `steady_decode_tps` (time-weighted over windows with
running requests; windows with `Running: 0` are counted in
`steady_dropped_windows`) and `boot_markers`. vLLM sums absolute interval
counts (AR exact); γ is reconstructed per line as drafted/(accepted/(MAL−1))
and, when consistent across the log, reported as `gamma` — then τ is exact
(`1 + γ·ΣAccepted/ΣDrafted`); otherwise τ falls back to reconstructed verify
steps and is flagged `tau_derived_drafts`. SGLang only logs ratios, so τ is
weighted by `gen throughput × Δt` (`tau_time_weighted`; Δt from timestamps,
capped at 3× the median cadence so pauses do not weigh, default 10 s) and AR
is a lower bound (`ar_lower_bound`, the denominator assumes a full γ per
round). A log with decode windows but no speculative lines (a no-spec
baseline) parses with exit `0` and `no_spec_windows: true`. Exit `2` when the
log has neither spec nor decode windows (boot-only capture), `3` when it
carries more than one engine boot (counted as max of init/start signatures —
windows not attributable), partially drifted spec lines
(`unparsed_spec_lines`), or an unknown/mixed format. The JSON is printed even
on failure with an `error` field. Tail-captured logs (`docker logs | tail`)
carry `boot_markers: 0`.

Prompt changes to the production pipelines travel through the bench first:
a candidate wording runs as an additive `-v2` variant axis side by side with
the baseline (same model, same server, same run — the fairest A/B), and only
a variant with measured benefit on format-breaking models and no regression
on strong ones is promoted into the production prompt. The variant axis is
then retired, since the base axis replays the production prompt and would
double the change. Promoted hardenings so far: the rerank count-match sentence
and the cluster-label single-key sentence (A/B 2026-08-15).

### Retrieval gold set: ctx-goldset

`ctx-goldset` builds the query sets that the retrieval-weight measurement scores
against. It is a sibling of `ctx-goldbench` and shares its determinism
discipline (fixed default seed, provenance stamp), but it reads the live store
instead of a dataset repo. Seven slices, reported separately and never pooled —
the known-item slice is structurally trigram-friendly, so a mean across slices
would transfer a figure between instruments that do not share one:

```bash
cd go && go build ./cmd/ctx-goldset
set -a; . .env; set +a                      # CONTEXT_DB_* into the environment
export CONTEXT_DB_HOST=<db-ip>              # only when the store is not on localhost
./ctx-goldset ki     -n 300                 # query = paraphrased title, gold = that block
./ctx-goldset q      -n 225 -concurrency 2  # content-derived questions, on-prem generator
./ctx-goldset qfinal -n 200 -drop 12,77     # hand-check rejects out, seeded DERIV/HOLD split
./ctx-goldset real   -n 150                 # real access-log queries, redaction sweep
./ctx-goldset sess        -n 120            # session windows, gold = daily reports + window blocks
./ctx-goldset mh          -n 100            # dream-link bridges at confidence >= 0.7, gold = both ends
./ctx-goldset glob        -n 80             # aggregating tag questions, gold judged later
./ctx-goldset glob-konstr -n 50             # the same question family with cluster gold — FLOOR CHECK
./ctx-goldset pool   -control 5             # blind pooled judgement template, -slice glob for G-GLOB
./ctx-goldset judge  -llm   -template judge-<run>.jsonl        # machine verdicts on-prem, resumable
./ctx-goldset judge  -kappa -controls judged-<run>-controls.jsonl -kappa-min 0.6
./ctx-goldset judge  -draw  -judged judged-<run>.jsonl -draw-seed <seed>  # stratified draw + blind sheet
./ctx-goldset judge  -gold  -sheet fable-sheet-<run>-filled.jsonl -judged judged-<run>.jsonl
./ctx-goldset judge  -calibrate -sheet fable-sheet-<run>.jsonl -kappa-min 0.6 -flip flip.json
./ctx-goldset ingest -judged judge-<run>.md # the filled-in judgements back in as labels
./ctx-goldset stamp                         # refresh digests + corpus contamination stamp
```

The DSN comes from `-dsn`, or without it from `CONTEXT_DB_*` in the environment —
the same source `ctxd` and the DB-direct operator tools read. The tool parses no
env file of its own, so the sourcing line above is what puts the credentials
there.

`-dry-run` draws and counts the candidates of the four multi-gold generators
without a single model call — the way to check a construction before spending
the one generation run a slice gets.

**A machine verdict is admissible only as far as kappa says it is.** `judge -llm`
sends the pooled candidates through the same on-prem chain the generators use and
appends every verdict to a journal, so an aborted run continues where it stopped
and no cell is judged twice. Beside the filled template it writes a *calibration
sheet*: the mandatory control draws of `pool -control`, each carrying the machine
verdict and an empty `control_judgement` column. A second judge fills that column;
`judge -kappa` then reports Cohen's kappa per slice and overall, and per gate
whether the machine verdicts carry the decision at all. Three things leave a gate
`nicht entschieden` — no calibrated pair, kappa below the threshold, or a marginal
shift between the two judges (exact McNemar, alpha 0.05, the flip case). That
verdict is neither a pass nor a failure: it says the decision may not rest on
these labels yet. `-kappa-min` has **no default** on purpose — a threshold named
after seeing the data describes the result instead of testing it. An endpoint
that is not on-prem aborts the run before the first cell, on both axes the
registry offers (declared locality and the actual host), and model, endpoint and
prompt digest reach the stamp. Every chat call of the tool — the G-Q generator, the
generators of the multi-gold slices and the judge — follows a redirect only within the
origin (scheme, host and port) of the backend's `base_url` and refuses one anywhere else
before it is sent (`internal/clientkey`), so a redirect cannot carry block content past
the on-prem check; before, a 307 or 308 to any host was followed with the body. A block
goes out on its effective level: its sensitivity raised by the floor of its scope
(`pool.scope_sensitivity_floor` of the operator and of the scope's owner), read with the
server's own functions from the database the tool draws from, and a question under
judgement at `pool.default_query_sensitivity`. A prompt whose level is above the `trust`
of the `-backend` row ends the run before the first call, and so does a floor that cannot
be read; up to 5.103.123 a block of any level went to any on-prem row. A proxy
the environment names is the exception, as for `ctx-goldbench` above: with
`HTTP_PROXY` set and an `http://` `base_url` that is not loopback, the call goes to it.

**`-draw` / `-calibrate`: calibrating on the population that decides.** The
control draws `judge -kappa` reads are, by construction, disjoint from the pooled
candidates — the run above calibrated the noise probe rather than the judgement
set, and at judge/second-judge positive rates of 0.0200/0.0027 the kappa
denominator is 0.0226, which capped the achievable kappa at 0.2317 whatever the
verdicts were. `judge -draw` replaces the sample: a fully judged CORE of 20
queries (14 local + 6 global, drawn by hash rank so an auditor can reproduce the
selection with sha256sum and sort), a stratified calibration sample over the
remaining queries — S1/S2 split the machine-positive cells by arm overlap, S3/S4
the machine-negative ones by best arm rank — and 60 of the old control cells,
which keep feeding `ControlHitRate` and nothing else. It writes a blind sheet and
a separate answer key: stratum, weight, core membership and machine verdict live
only in the key, because a stratum label *is* the machine verdict. The key
carries no timestamp, so two draws of one seed are byte-identical. `-draw-seed`
has **no default**, for the same reason `-kappa-min` has none.

`-core-queries local,global` re-allocates that core, and it accepts a **0 for
exactly one of the two regimes**. The local/global partition is a property of
G-REAL; G-GLOB is 80 corpus aggregations that carry `global` throughout, so
`-core-queries 0,12` states "draw nothing from local" instead of asking the tool
to guess it. The regime asked for 0 is skipped whole — no selection, no row in
the key — whether or not it has a population. Both at 0 is refused: the core is
the census the metric anchor and the projection rest on. `-strata` stays strictly
positive, because its five numbers are sample sizes inside strata that are drawn
from by construction, and a 0 there would be a stratum weight of N/0.

`judge -calibrate` joins the filled sheet back by `(query_sha256, block_id)` and
reports weighted and unweighted kappa, the judge's sensitivity and precision as
stratified ratio estimates with intervals, the `?`-rate per stratum, and the
control hit rate. The verdict vocabulary gains `?` = "not decidable on this
excerpt", which counts as 0 and is reported as a rubric quality figure. Under the
second-judge-as-gold reading the kappa threshold changes what it decides: not the
gate, but the REACH of the machine labels (`voll` / `nur-kern`). The gate
authority is the metric flip — the same comparison scored against both gold
sources on the core (`armsweep.GoldFlip`) — and an absent flip computation leaves
the gate `nicht entschieden` rather than passing it.

`judge -gold` writes the two gold variants the flip test needs side by side:
`fable-kern` over the core queries and `judge-uebertragen` over the whole slice.
Neither rewrites the slice file — they are new files, so the two readings stay
comparable instead of one replacing the other. `ctx-armsweep goldflip` then
scores one baseline/variant pair twice over one dump, once against each variant,
and writes the paired interval of the per-case difference in the shape
`judge -calibrate -flip` reads. Both variants keep the case indices of the slice
they came from (`WriteJSONLKeepIndex`): a subset renumbered 0..n would carry case
keys that match no dump record, and the flip test would compare an empty
intersection while reporting a clean zero.

**Why the multi-gold slices exist.** G-KI, G-Q and G-REAL carry exactly one gold
id per case. A one-gold slice cannot show the use of an aggregating layer; it can
only punish it as displacement of the single gold block. `G-SESS`, `G-MH` and
`G-GLOB` are multi-gold by construction, and the scorers already handle it —
`evalscore.RecallAtK` and `NDCGRanked` take a gold set.

**`G-GLOB-KONSTR` is a floor check, not a result.** Its gold comes from
`graph_cluster_member`, which is circular against the graph layer it would judge:
a catalog block finding cluster members would score as retrieval quality. It is
therefore reported as its own row (`rollout_criterion: false`) and left out of
`armsweep.ReportSlices()`, which is the set every gate walks. `FloorSlices()`
names it; `CensusSlices()` is what the report census iterates.

**`G-REAL-local` / `G-REAL-global` are regime strata, not slices of their own.**
With `-regime-labels <file>` on `score` or `compare`, the X-W0 label file
(`query_sha256` → `local`/`global`) splits G-REAL into the two regimes the
literature measures *opposite* winners in — 131/19 on the 150 real queries — and
the report carries each half as its own census, metric, effect and (in `compare`)
MDE row. The total row stays where it is and keeps every figure it had; without
the flag the report is byte-identical to the one before the split existed. The
halves are `rollout_criterion: false` for a reason sharper than the floor one: a
stratum is a *subset* of a row that already votes, so letting both vote would
count the same cases twice in G-NOISE's interpretability conjunction and in
G-WIN's regression veto. `StratumSlices()` names them, and every gate keeps
walking `ReportSlices()`. A G-REAL case the label file does not cover aborts the
run (exit 4) instead of falling into a "rest" half nothing in the report names.

Two construction rules are stated in the stamp rather than in a commit message.
The **session window** is half-open `[day 00:00Z, day+1 00:00Z)` over the date in
the daily report's TITLE (a report written after midnight still belongs to the
day it names); span windows are disjoint runs of consecutive reported days, and a
window whose gold set exceeds `-max-gold` is dropped rather than trimmed, because
trimming would label genuinely relevant blocks irrelevant. The **dream-link
floor** is the constant `goldset.MinDreamConfidence = 0.7`: the link audit
measures 56 % correctness overall but 100 % at 0.7 and above, so below the floor
roughly half the gold would be wrong.

`pool` and `ingest` are stage 2 and belong to the pooling construction described
under [Blind relevance judgements](#blind-relevance-judgements-for-g-real-pool--ingest).

Four rules are enforced by the tool, not by discipline:

- **Path guard.** Every write is confined to
  `.project/goldset-retrieval-2026-08/` (private submodule, root-only, untracked,
  CI skips it — gold data is never a `context_blocks` row, or it would sort
  itself into the measurement it exists for). A relative name is joined to that
  root, an escaping or symlinked path is refused, and files are written 0600.
  `--allow-outside-goldset` is the only override and is recorded in the stamp.
- **On-prem generator.** `q`, `sess`, `mh`, `glob` and `glob-konstr` are the
  points where private block content reaches a model. The backend row must
  declare `locality` `local`/`lan` **and** resolve to a private host — the
  registry column is editable state, not a proof, so a mislabelled row still
  aborts (exit 2). The same assertion runs again at stamp-write time
  (`RequireOnPremStamp`): a stamp that would record an external endpoint is
  never written, because the stamp is what a later reader trusts. The row's own
  `extra_body` travels into the request, which is how `enable_thinking=false`
  stays set for qwen38 on SGLang.
- **Redaction sweep.** G-REAL texts and every generated question run through
  `internal/sensitivity` plus a Bearer-token rule. A hit is **discarded**, never
  carried on redacted — a part-redacted query is no longer a real query. The
  draw also filters
  `metadata->>'source' <> 'armsweep'`, so the sweep driver's own logged queries
  cannot be resampled as user queries.
- **Read-only DB.** The connection sets `default_transaction_read_only=on`; the
  tool cannot write to the corpus it measures.

`STAMP.json` carries generator model/endpoint/locality, the frozen prompt's
sha256, the sampling and split seeds, the DERIV/HOLD fingerprint, per-slice `n`
and discard counts (a measured zero is emitted, not omitted), a per-slice
**profile** (construction, gold source, declared bias, rollout role, window rule
or confidence floor, and the model that wrote the questions), the `population`
block that names the ground set a figure was drawn from instead of implying one,
and the corpus `max(created_at)` at draw time — the reference against which later scoring flags
contamination-suspect hits. It also records `build_vcs_revision` from Go's build
stamp — named for the build, not the draw, because in a linked git worktree Go's
repository walk can land on the enclosing checkout. Reports cite a query as
`slice + index + sha256` prefix; full texts stay in the gold directory.

### Arm-weight sweep: ctx-armsweep

`ctx-armsweep` measures the four fusion weights `ctx_rrf` has always carried
(semantic 0.45, `fts_de` 0.20, `fts_en` 0.25, trigram 0.10, k = 60) against the
gold set `ctx-goldset` builds. It rides the admin-gated `arm_ranks` seam on
`POST /api/query`, records the per-arm ranks a real request produced, and
re-fuses them offline under 16 configurations. Four subcommands, deliberately
separate runs (`compare` is described further down):

```bash
cd go && go build ./cmd/ctx-armsweep
./ctx-armsweep prime                                   # pins + embed cache warm-up, nothing scored
./ctx-armsweep dump  -pins pins-<run>.jsonl            # measurement run V0
./ctx-armsweep dump  -pins pins-<run>.jsonl            # measurement run V0' (same pins)
./ctx-armsweep score -dump dumps/<A>.jsonl -dump-b dumps/<B>.jsonl
./ctx-armsweep score -dump dumps/<A>.jsonl -regime-labels x-w0-labels.jsonl
```

Five properties are enforced by the tool, not by discipline:

- **The named slices, or a refusal.** `-slices` defaults to the whole registry
  (`G-KI,G-Q,G-REAL,G-SESS,G-MH,G-GLOB,G-GLOB-KONSTR`, 1 000 cases) and loads
  exactly the names it is given, always in that artefact order. A name the
  registry does not know, an empty list, or a named slice whose file carries no
  cases each abort the run and name the offender. Until wave X-W1a the loader
  walked a three-entry table of its own instead of the names, so the four
  multi-gold slices of M-W5 were dropped in silence: a `prime` over all seven
  names primed 650 of 1 000 cases and exited 0. The stamp follows the loader —
  `prime-<run>.json` names the slices actually loaded, and `gold_sha256` covers
  exactly their files, so a three-slice noise pair and a seven-slice conditional
  dump are refused as incongruent instead of compared.
- **Pins, or nothing.** `prime` captures the translation and temporal-expansion
  results as pins; `dump` refuses a case without one instead of falling back to
  the unpinned path. A partly pinned run is neither a pinned nor an unpinned
  measurement, and the difference would be invisible in the artefact.
- **Drift protocol.** Every dump is bracketed by a corpus census (per type:
  `count`, `max(created_at)`, `max(updated_at)`, null embeddings; plus the
  lifecycle stamps of the labelled blocks). A mutated or vanished gold block, a
  **retrievable** type jumping from 0 to >0 null embeddings, or more than ±0.5 %
  movement in the retrievable block count discards the run — the file is renamed
  to `.aborted`, never deleted, because it is the only record of the drift.
  Excluded types are exempt from the null-embedding rule: the live corpus holds
  thousands there as standing policy.
- **Retry budget.** Two retries per query on transport/5xx faults, then the case
  is EXCLUDED and listed — never replaced by a substitute, which would change
  the population a report is computed over without saying so. A 4xx from the
  seam is a configuration error and stops the run at once. Exclusions apply as
  the UNION over the dump pair.
- **Deterministic reports.** `score` touches no network and no clock beyond one
  header line, so two runs over the same dump produce byte-identical bodies.
  Reports cite a case as `slice + index + sha256` prefix; dumps and pins carry
  the effective query texts and therefore live inside the gold directory at 0600
  under the same path guard, with `-allow-outside-goldset` as the only override
  and `allow_outside_goldset: true` in the report when it was used.

The API key (`-api-key`, else `CTX_KEY` or the config file) goes only to the
origin of `-base-url` (scheme, host and port), by the rule the ctx CLI holds
`CTX_BASE_URL` to ([CLI reference](cli.md#cli-reference)) and through the same
code (`internal/clientkey`). A redirect within that origin is followed; one
anywhere else — an `http` → `https` upgrade on the same host included — is
refused before it is sent, neither the key nor the query leaves, and the run
fails naming the target (for an upgrade, also the `-base-url` to use). A base
URL without an `http` or `https` host is refused before any request is sent.
Both are configuration errors, not transport faults: no case is retried or
excluded for them, and the run exits `1`. Before, the driver followed such a
redirect with the key, and `prime` against an unusable base URL excluded every
case and exited `0`.

`V0` and `V0'` are the same configuration on two independent dumps: their
disagreement is the instrument's noise floor. Gate **G-NOISE** (Recall@5
discordance ≤ 5 % and a paired 95 % CI of ΔnDCG@10 containing 0) must pass, or
the report marks itself uninterpretable and no variant is a result. Gate
**G-WIN** is decided on `G-Q-HOLD` alone — the half of the seeded 50/50 split
that was not derived on. V1 is the single pre-registered primary comparison at
95 %; the other 13 run at 1−0.05/13 and, if they clear, are labelled "candidate,
unconfirmed".

`score -damping-type <block type>` adds a **second family**: the damping curve of
one block type over ten support points (0.05, 0.10, 0.15, 0.20, 0.30, 0.35, 0.50,
0.70, 0.85, 1.00 — the grid contains every factor the registry currently assigns,
so the status quo is always one of the points). Since migration 142 every dump
row carries its `type_name`, and `type_factor` multiplies into the score *after*
arm membership is decided, so the whole curve is re-fused from one dump without
measuring anything again. It is reported in its own section and deliberately
carries **no** G-WIN verdict: the optimum is a finding for whoever sets the
registry value, and ten extra rows in the variant table would silently loosen its
fixed 13-comparison Bonferroni level. Asking for a curve over a dump measured
before migration 142 is a hard refusal (exit 4), not a fallback — such a dump has
no type names, so the curve would come out flat by construction rather than by
measurement.

`compare` is the fourth subcommand and answers a different question: not "which
weight vector is better" but "what does this CONDITION do" — dump A measured
without a block type, dump B measured with it.

```bash
./ctx-armsweep compare -dump-base dumps/B0.jsonl -dump-cond dumps/B1.jsonl \
    -noise-pair dumps/V0.jsonl,dumps/V0p.jsonl
```

It is a subcommand of its own rather than a second flag on `score`, because
`score -dump-b` is the V0′ **replicate**: there a difference is noise, here it is
the signal, and carrying both roles on one flag would take the report's own
definition of noise away from it. Five properties:

- **No noise floor, no comparison.** `-noise-pair` is mandatory and must name the
  V0/V0′ pair of the SAME campaign; a missing pair or a red G-NOISE refuses with
  exit 3. The refused run still writes its report — the evidence is what an
  operator needs to find the determinism source.
- **Campaign congruence, or exit 4.** All four dumps must share the priming run
  (`pin_run_id`/`pin_sha256`), the gold bytes, `migrations_max`, the post-fusion
  stage state, `instance_kind` (read off the RAW stamps, never off the merged
  report env) and the three ANN knobs of the semantic arm: `hnsw.ef_search` from
  the dump stamp, `hnsw.iterative_scan` and `hnsw.max_scan_tuples` from the
  per-case selector state, which is where migration 142 decides them.
- **Three deltas and two admission rules.** ΔnDCG@10, ΔRecall@5 and ΔMRR@10 per
  slice, each with a paired bootstrap CI, plus McNemar on Hit@5. An effect counts
  as readable only if its CI excludes 0, it exceeds the slice's own MDE, and its
  discordance exceeds that of the replicate pair — a condition that moves fewer
  cases than the instrument moves on its own is not separable from noise.
- **Displacement table.** Per slice: how many top-5 places the shadow types hold,
  which types lost places, and how many displaced blocks were labelled relevant.
  Without labels on a slice the last column stays empty and the report says so.
- **Resolution report.** The half CI width of ΔnDCG@10 between the two identical
  runs IS the smallest difference a slice can show (MDE). Above 2 pp the slice is
  declared "not resolvable for effects of literature size" before any effect is
  read. Dumps are read **streamed** and may be gzip-compressed (`.jsonl.gz`): a
  comparison holds four dumps at once, and at 290 000 records each that is the
  difference between ~40 MB and over 1 GB of resident memory.

Two of those congruence fields have a history worth knowing, because both were
measured as holes rather than reasoned about.

**`instance_kind` is stamped on every dump, not only on shadow dumps.** The
driver reads `server.instance_kind` off the measured instance before the first
measurement request of any non-dry run; an instance that answers the key but
says nothing is stamped `unknown`, never empty. Until wave X-W3a the label was
read only when the run also named `-shadow-types`, so the campaign rule it
serves — F-32, all dumps of one campaign come from ONE instance — guarded none
of the dumps a campaign is actually built from: an empty field compares equal to
an empty field, and a comparison of two measure-copy dumps against a **live**
noise pair ran through with exit 0. Empty now means a dry run or a dump written
before X-W3a. Such a dump still LOADS; a campaign that mixes it with a stamped
one is refused, and the refusal says which side was never stamped.

**A comparison may DECLARE one congruence field as its own condition**
(`-condition-field`). Some measurement waves have as their condition exactly
what the congruence rule forbids — wave X-W2b writes `cluster.inject_max` from 3
to 0, and `post_fusion_stages` is a congruence field, so the contract step of
that wave exited 4. The declaration is deliberately not a generic allow flag: it
names ONE field out of a closed list (today: `post_fusion_stages`), an unknown
name is refused with exit 3 and writes no report, every other field stays as hard
as it was, and the declaration is printed as its own report block with the values
of base, cond and the noise pair. Two consequences ride with it: the replicate
pair must not straddle the declared field (a replicate is a replicate in every
field, or the noise floor measures the condition), and `post_fusion_stages`
switches the metric basis from the offline fusion to the **delivered** ranking.
That switch is the substance of the declaration, not a convenience — the
post-fusion stages run after `ctx_rrf`, so the arm ranks a fusion is recomputed
from cannot carry them (X-W2b measured byte-identical arm signatures across
`inject_max` 0, 3 and 20). Computed on the fusion, such a comparison would return
exactly zero with a full bootstrap CI around it: a tautology in the shape of a
measurement. The delivered window is capped at the server's limit, so the report
names the longest one it saw — `nDCG@10` over a five-entry list is `nDCG@5`.

The census reaches the driver as an **additive, opt-in, server-admin-only**
`drift` section of the existing `POST /api/manage` `stats` action — not as a new
endpoint. A stats request that does not ask for it gets the byte-identical
response it always got, which matters because the statusline polls that action.
`gold_ids` carries at most **10 000** ids per census — enough for the multi-gold
slices, and a hard error above it rather than a silent truncation, because a
dropped id would come back as an absent block and read as drift. The lifecycle
lookup runs in chunks of 1 000 underneath; the answer stays ordered by id, so
the chunking is invisible to the driver.

What the instrument does **not** measure is everything after `ctx_rrf`: gravity,
cluster injection, graph expansion, the aggregate fold and the rerank stage are
recorded (delivered order in the dump, stage config in the env stamp) and never
re-simulated. Details, the operating notes (off-peak, `-concurrency 1`, not
alongside dream) and the `via_post_stage` caveat live in
[`go/cmd/ctx-armsweep/README.md`](../go/cmd/ctx-armsweep/README.md).

### Blind relevance judgements: `pool` / `ingest`

Two slices have no constructive label. G-REAL is drawn from the access log —
nobody wrote down which block answers a question a user once asked — and G-GLOB
is an aggregating question whose gold is judged rather than constructed (E-9).
Stage 2 supplies the labels for both from a judgement over a **pooled, blinded**
candidate list. The tooling is `ctx-goldset pool` and `ctx-goldset ingest`; the
judging in between is deliberately not part of the tool.

```bash
./ctx-armsweep prime                                   # writes pool-<run>.jsonl (top-20 per arm; G-REAL + G-GLOB)
./ctx-goldset  pool   -control 5                       # judge-<run>.jsonl + judge-<run>.md + pool-key-<run>.json
./ctx-goldset  pool   -control 5 -slice glob           # judge-glob-<run>.* + pool-key-glob-<run>.json
#              … the open column is filled in …
./ctx-goldset  ingest -judged judge-<run>.md           # labels g-real.jsonl, merges the G-REAL profile
./ctx-goldset  ingest -judged judge-glob-<run>.jsonl -out g-glob.jsonl   # the same for G-GLOB
./ctx-goldset  stamp                                   # refresh digests, STAMP.json final
```

`-slice` takes a judged slice (`glob`, `g-glob` and `G-GLOB` are the same
request) and defaults to G-REAL, so an invocation without it writes exactly what
it wrote before wave C4-3b. A slice whose gold is CONSTRUCTIVE is refused rather
than resolved to a default. Both judged slices come out of one priming run and
share its run id, so every template but the G-REAL one carries its slice in the
artefact name — otherwise the second build would overwrite the first template
and its control key, and both writes would succeed. `ingest` reads the slice off
the case file it labels and stamps that slice's profile; it refuses a file whose
gold is constructive, because pooled judgements would overwrite it.

The construction is pre-registered (design 04 §4.5) and enforced by the tool:

- **Pool.** Per query the union of the top-20 of all four solo arms, taken per
  arm rather than from the fused order, so the pool does not inherit the very
  weighting under measurement. `prime` pools the two slices whose gold is
  JUDGED rather than constructed: G-REAL, and G-GLOB since wave C4-3a. Both
  land in the SAME `pool-<run>.jsonl`, keyed by slice/index/query digest, so a
  consumer selects a slice by reading the entries — which is what `ctx-goldset
  pool -slice` does since wave C4-3b. A pool file from an older priming run
  carries no G-GLOB entries at all, and the tool says so instead of failing on
  the first case.
- **Control sample.** Plus five blocks drawn uniformly (seeded) from the
  retrievable set, excluding what is already pooled. Pooling bias is the
  declared residual of this method; the control sample is what makes it a
  NUMBER — the share of uniform draws a judge calls relevant lands in the stamp
  as `control_hit_rate`. Without the key file that rate is not computable, and
  the ingest refuses rather than stamping a zero that would read as "no bias".
- **Blind.** The template carries the query, the block id, the title and a
  600-character excerpt — no rank, no arm, no marker for a control draw, and no
  such field even in the JSONL. The candidate→control mapping lives in a
  separate `pool-key-<run>.json` read only at ingest time. The order is a
  seeded permutation derived from the seed AND the query digest, so every query
  has its own reproducible order instead of one order a judge could learn.
- **No silent negatives.** The verdict vocabulary is `1`/`0`/`y`/`n`; a row left
  at `_` is an error naming the line, never a "not relevant". A query whose pool
  holds nothing relevant KEEPS its place with empty `gold_ids` and is counted as
  `no_relevant` — dropping it would remove exactly the queries retrieval is
  worst at, and every later metric would be computed over a population selected
  by the thing under measurement.

Both template forms are equivalent: the markdown table is one keystroke per row
at a fixed offset for a run of roughly twelve thousand rows, the JSONL is the
same content for a script. `ingest` detects which one it was given, backs up
`g-real.jsonl` to `.bak-<date>` before rewriting it, and merges the G-REAL
profile (`n`, `labelled`, `no_relevant`, `pool_p50`, `pool_max`,
`control_hit_rate`, `pool_run_id`, `pool_seed`, judgement file and digest) into
`STAMP.json` on the RAW document — a field written by another wave survives the
rewrite instead of being dropped by a typed round trip.

### Wire-contract freeze (workflow UI)

The workflow-UI API client (`go/web/src/lib/api/issues.ts`, `types-registry.ts`) and the SPA e2e/vitest fixtures both eat the **same** contract-freeze JSONs in `go/web/src/lib/api/__fixtures__/*.json` (issue list/detail/comments/board/mutate, project list, sync status, type list). Those files are re-serialized from the live handler structs (W6/W7/W11/W4/types) by the Go golden `TestContractFreezeGolden` (`internal/handler/contract_freeze_golden_test.go`) — a drift on either side turns it red before deploy (closes the fixture-drift gap: the FE mocks can no longer diverge silently from the Go wire). To regenerate the JSONs after an intentional wire change, review the diff from:

```bash
cd go && UPDATE_FREEZE=1 go test ./internal/handler -run TestContractFreezeGolden
```

The path prefix of the whole workflow surface lives in exactly one constant each (`ISSUES_BASE` = `/api/project`, `TYPES_BASE` = `/api/types`); the client functions and the e2e fixture namespace matcher (`go/web/e2e/issue-fixtures.ts`) both import it, so an un-mocked path inside the namespace hard-fails loudly (599) instead of a benign `{success:true}`.

### Live tier (PV10) — real ctxd, production write paths

Beside the browser-mocked suite there is a second, small tier (`go/web/e2e/live/`, ≤ 15 `@live` specs) that runs against a **throwaway** ctxd + Postgres brought up per run by `docker-compose.e2e.yml` (`bun run e2e:live` → `run-live.sh`). It proves the classes the mock tier cannot: real server **enforcement** (tenant isolation with a positive control), fixture-**shape** truth (W10), and real **SSE transport**. The corpus is seeded **only through production write paths** (`tenant-create` → `store` → `issue-create`), so the seed itself is an integration test of those handlers and no hand-written shape can drift from the server. A three-layer **fail-closed target gate** (`seed.ts`, design 06 §3.6) refuses to write to anything but the job-local instance (env-gate + host binding, a per-run bootstrap-key handshake via `GET /api/whoami` — the PV10a `CTX_BOOTSTRAP_ADMIN_KEY` mints the first server-admin key only on an empty DB, [operations](operations.md#environment-variables), and the key is valid solely against the instance that dies with the stack). The tier makes **no pixel assertions** — no screenshot baselines here. Runbook, the three negative gates (W10 shape-mutation / target-gate refusal / leak-detector), the trace-secret handling and the **release-gate rule** (a version tag needs a green `web-live` run on the tagged commit — the "CI is truth" rule extended to the live tier, enforced by the `verify` job of `release.yml`; with the staging-redaction caveat) live in [`go/web/e2e/live/README.md`](../go/web/e2e/live/README.md). CI runs it on every push to `root` (each merge is a release candidate), nightly (`schedule`), on `workflow_dispatch` and on PRs labelled `e2e-live` — never on every PR (the mock `web` job stays the per-PR frontend gate).

## Coverage

`coverage.sh` measures Go statement coverage across every suite that runs the
code and merges the results: a block counts as covered when any suite executed it.

```bash
bash coverage.sh                    # unit + integration (-coverpkg=./...), needs Docker, ~30 min
bash coverage.sh --short            # unit tests only, no Docker
bash coverage.sh --system           # + test.sh and eval.sh against a -cover build (compose stack)
bash coverage.sh --html             # + coverage.html of the merged profile
```

It reports two denominators — the whole Go module, and the packages that ship in
the `ctxd` and `ctx` binaries (`go list -deps ./cmd/ctxd ./cmd/ctx`), which leaves
out the benchmark and eval tooling — plus the shipped packages with the most
uncovered statements. Output goes to `.gotmp/coverage/` (`coverage.txt`, the merged
profile `merged.out`, logs). The web UI (Svelte/TypeScript) is not part of the figures.

`--system` never touches the live instance. It clones the live database
TimescaleDB-aware (pre/post restore), without the rows of the call archive, into a
throwaway database (`COV_DB`, default `ctx_cov`), starts the live image with an
instrumented `ctxd` and the live container's environment pointed at the clone
(`127.0.0.1:$COV_PORT`, default 18080), turns the background loops off there (Dream,
distill, recall check, overview labelling — they would execute code no test asked
for), and runs copies of `test.sh`/`eval.sh` whose `.env` points at the clone. Clone,
container and the copied `.env` files are removed on exit, also on failure. Afterwards
it checks the live database for test blocks written during the run and fails if it
finds any.

Measured 2026-10-24 (v5.24.1) with `--system`: 79.3 % of the shipped code
(29,619 of 37,341 statements), 77.3 % of the whole module; unit tests alone 43.3 %
of the shipped code.

## Bundle byte budget (Web, PLc)

The release bundle is guarded by a deterministic on-disk byte gate: `bun run test:budget` (in `go/web/`) reads **every** `dist/**/*.{js,css}` artifact plus its precompressed `.br` sibling — the bytes the Go handler actually serves (verify lens = release lens) — and asserts against `go/web/e2e/perf/chunk-budget.json`: a per-chunk budget for every chunk (named override or per-extension default), a transfer total, and a "no missing `.br` sibling at/above the compression threshold" invariant. Zero runner variance (pure byte counts, no browser). Run it **after a real release build** (`bun run build`, no `VITE_E2E`); a missing/empty `dist/` is a hard red, never a skip.

Budgets were calibrated **inside the digest-pinned toolchain container** (brotli output is toolchain-version-sensitive; the plugin runs at brotli default Q11). Runbook: a `toolchain.lock` digest bump is a **re-baseline event** — re-measure in the new container and update `chunk-budget.json` (budgets + `toolchain_lock_sha256_12`) in the same commit, otherwise the gate goes falsely red after the update. Loosening a budget is a visible decision with a reason in the commit message, never a silent side effect of a feature commit.

## Lighthouse timing trend (Web, nightly — never a gate)

`bun run perf:lhci` (in `go/web/`, config `lighthouserc.cjs`) runs Lighthouse 3× against a statically served release build and writes lhr reports to `e2e/perf/.lhci/`. Role boundary: **bytes are judged by the PLc budget gate above** — LHCI is a lab **timing** probe only, runs nightly in CI (`web-lhci` job, schedule + manual dispatch, never on PRs) and every assertion is warn-only with deliberately uncalibrated thresholds. Lab timings on shared runners carry a **±20–40 % noise floor**: a single run is never signal, only jumps beyond ~40 % across the trend are. If timing budgets are ever introduced, calibrate them from the **median of several nightly runs**, never a single run. Chromium and node come from the pinned toolchain image; verdicts are only comparable in-container.

## Visual baseline governance (Web e2e)

Screenshot baselines (`go/web/e2e/__screenshots__/`) are the frozen "objectively good" reference for the UI: the taste judgement is made once, at baseline approval — afterwards every pixel deviation is a measurable diff, not an opinion. Baselines are only valid when rendered inside the digest-pinned toolchain container (`go/web/e2e/toolchain.lock` pins the image digests; `bash go/web/e2e-visual.sh --update` is the only regeneration path — CI has no update path and only compares). `--update` runs Playwright with `--update-snapshots=changed`: a baseline is rewritten only when it fails the comparison (a missing one is written), so an unchanged shot keeps its bytes. Playwright arguments go after `--`, also with `--update`: `bash go/web/e2e-visual.sh --update -- e2e/smoke.spec.ts -g blocks` refreshes the matching baselines of one spec.

The comparison runs at `maxDiffPixels: 0` (with a calibrated per-pixel `threshold` for compositing anti-alias jitter) — a deliberately strict global policy. The **only** sanctioned relaxations are per-shot (design 05-§8.E3 / 06 §4.3 escalation ladder: mask → stylePath → per-shot `maxDiffPixels`), never a global loosening. A per-shot budget lives on a `PageState.visualTolerance` (contract registry) with a mandatory reason + issue anchor and is validated structurally. The single current use is the board **empty** state: the self-hosted Mono draws accent-blue glyph edges against the wide `surface-0` field, and under parallel-worker load the pinned SwiftShader rasteriser wobbles one such edge pixel by ±1 LSB (deterministic in isolation, not retry-clearable on that sparse shot). Its `maxDiffPixels: 4` tolerates the measured 1-pixel jitter and stays orders of magnitude below any real regression on that shot.

Any commit that touches `__screenshots__/` or adds a11y-debt entries (`go/web/e2e/a11y-baseline.json`) must carry a **`[baseline]`** marker in its message plus a one-line reason. The `commit-msg` hook rejects it locally (fast feedback), and the CI marker gate rejects it on the PR (enforcement that survives `--no-verify` and dead hooks). A squash merge replaces those commits with one whose message is the PR title and body, and the push run on root reads that message alone (its range starts at the previous root tip; the PR label is not visible to it): when a PR touches baselines, its body must carry the `[baseline]` marker plus the reason, or the root run fails the gate after the merge (v5.34.0, PR #178). Shrinking the a11y debt (ratchet) needs no marker. Baseline changes live in their own commits, never mixed with feature code, and are **batched per wave group** (one consolidated `[baseline]` commit per group, squashed before merge) to keep the non-delta-compressible PNG history rate bounded.

**Playwright/toolchain upgrade runbook** — an image bump and the baseline regeneration are ONE coupled step, never separate:

1. Bump the image digests in `go/web/e2e/toolchain.lock` (the tag next to it is a human-readable label, the digest wins).
2. Regenerate: `bash go/web/e2e-visual.sh --update` (builds the container from the new pins, refreshes changed baselines inside it).
3. Commit lock bump + regenerated baselines together as ONE `[baseline]` commit stating the upgrade as the reason.

## Flake quarantine, budgets & trend (Web e2e, PV11)

Retries are declared infrastructure protection (CI `1`, local `0`), not a flake blanket. Every `flaky` outcome (a test that only passed on retry) becomes a visible CI annotation (`.github/scripts/flake-annotations.sh`) and flows into the nightly trend line. **Process rule: a test flaky twice within 14 days must be quarantined or fixed** — this is not optional (also stated in the `e2e/COVERAGE.md` header).

**Quarantine** is a `@quarantine` tag on the test **plus** an entry in `go/web/e2e/quarantine.json` (`title` + mandatory `issue` + `since`). The per-PR mock-tier gate excludes tagged tests (config `grepInvert`), while the nightly run keeps executing them (`CTX_E2E_QUARANTINE=1`, set on the schedule/dispatch `web`-job step) — quarantine means *observed, not forgotten*. Two gates in `e2e/contract/quarantine.test.ts` keep it honest: a **hard cap** of 5 entries (> 5 ⇒ red), and a **tag↔ledger bijection** (a tag with no entry ⇒ red `untracked quarantine`; an entry with no tag ⇒ red `stale`). The tag set is resolved structurally from `playwright test --list --reporter=json`, not from a source grep. The empty ledger is the healthy default.

**Runtime budgets** (`.github/e2e-budget.json`, calibrated) split the e2e wall time (from `report.json`) from the whole-job wall; over budget annotates, `> 10 min` fails the job. **Three consecutive runs over the e2e part budget trigger sharding** — the blob-reporter foundation is already laid, so activation is a documented YAML diff in `ci.yml` (`vars.E2E_SHARD`), currently dormant (measured e2e ≈ 77 s ≪ the trigger). Nightly, a dedicated `web-trend` job writes one duration+flaky JSON trend line per run (`e2e-trend.sh`, retention 90 d) and measures the cumulative `__screenshots__` git-history blob volume (`history-budget.sh`): it annotates from 60 MB and flags the documented escalation path (baseline orphan branch / Git-LFS) from 150 MB, but never auto-fails — that decision is taken with the measurement, not by the CI run.

## README infographic (docs/how-ctx-works*.svg)

The README architecture infographic is a hand-authored animated SVG in two theme variants, selected by GitHub's `<picture>` / `prefers-color-scheme` mechanism. **Edit only `docs/how-ctx-works.svg`** — all colors live in CSS custom properties inside the `/* THEME-START */ … /* THEME-END */` block, and `docs/how-ctx-works-dark.svg` is that same file with only this block swapped. To regenerate the dark variant after an edit, replace the theme block with the dark palette (GitHub dark colors: bg `#0d1117`, panel `#161b22`, accents `#3fb950`/`#58a6ff`/`#a371f7`/`#d29922`/`#f85149`) and keep everything else byte-identical — a `re.sub` over the marker block, never a hand-edit of both files. Icons are emoji (system font stack incl. Noto/Apple/Segoe emoji), arrow flow is a CSS `stroke-dashoffset` animation with a `prefers-reduced-motion` off-switch. Verify rendering with headless Chromium (`chromium --headless --screenshot=… --window-size=1200,2170 <url>`) — serve the file over HTTP, `file://` is blocked in some tools.

## Git hooks

Enable with `git config core.hooksPath .hooks`:

- **pre-commit** — refuses new files that look like secrets or private data and staged
  copies of `.env` secret values, checks the schema-contract manifest against the
  staged migrations (below), and runs `go vet -tags=integration` plus golangci-lint
  when Go files are staged.
- **commit-msg** — enforces a documentation review for `feat:` commits and schema migrations (`go/migrations/`): the commit must stage `README.md` **or** a `docs/*.md` file. Also enforces the `[baseline]` marker (above).
- **pre-push** — rejects a direct push of `root` to the canonical repository
  (`root` moves only by merging a pull request, see [GOVERNANCE.md](../GOVERNANCE.md)),
  requires annotated `v*` tags with release notes, and runs the deadcode gates when a
  tag is pushed.

### Migrations and the schema-contract manifest

`go/internal/schemacontract/manifest.json` is generated, never hand-edited, and names the
migration chain it was generated from: `generated_against.migration_chain_sha256` is the
sha256 of the `sha256sum` listing of every top-level `go/migrations/*.sql` in byte order of
the names (names starting with `.` or `_` included, as `go:embed` includes them) — one
line per file, whose hash is the checksum the migration runner records in `_migrations`.
Any byte change of a migration moves it, so an edit that leaves the schema
as it was (a condition inside a `DO` block, the wording of a `RAISE WARNING`) still yields
a different manifest — that field and nothing else — and there is always something to
stage.

The generator also deparses every index and trigger a second time, on an empty copy of its
table in a transaction it rolls back, and records that form as `restore_hash` where it
differs from the first: it is the form a `pg_restore` makes, which the contract takes as
the declared one too (issue #666). `TestManifestRestoreHashes` (integration) refuses a
checked-in manifest whose `restore_hash` entries are not what a restore makes, so a
migration that adds such an object is caught by the regeneration it needs anyway.

Regenerate after every change to `go/migrations/*.sql`, comments included (a comment
inside a function body is part of the definition the contract hashes):

```bash
cd go && go test -tags=genmanifest ./internal/schemacontract -run TestGenerateManifest
git add internal/schemacontract/manifest.json
```

The generator needs Docker and runs the chain on the local prod image
`pgvector-timescaledb:pg18` (built from `db-image/`; without it, it falls back to
`timescale/timescaledb-ha:pg18.6-ts2.31.0-r598.1` and records that in `generated_against.image`). It reads
the migrations from the working tree, so unstaged migration edits end up in the
fingerprint — stage or stash them first. The test itself takes about 5 s on a warm build
cache.

**pre-commit Gate 3.** Whenever a commit touches a top-level `go/migrations/*.sql` (added,
edited, renamed or deleted) or the manifest, the hook recomputes the fingerprint over the
staged files and refuses the commit unless the staged manifest names exactly that chain.
It hashes the bytes as staged, whatever `core.autocrlf` says: a working tree with CRLF
line ends yields a manifest the hook refuses, because CI and every build see the committed
bytes. It only hashes (the whole hook ran in about 35 ms for a commit to the chain of 76
files, against about 25 ms before), needs no Docker, and a commit that touches neither
path pays nothing beyond one `git diff --cached`. There is no comment-only exception any
more and no reason for `--no-verify`: a regeneration is the
way through for every migration change. `bash .hooks/pre-commit.test.sh` runs the hook's
test matrix against throwaway repositories; CI runs it in the `lint` job.

**CI.** `TestManifestNamesTheMigrationChain` (unit, no database) fails when the manifest
does not name the chain beside it — the stale manifest a schema-neutral edit leaves
behind, which the integration test `TestCheck_FreshDB_NoDrift` cannot see because the
schema matches; that test in turn fails on any schema difference between the manifest
and a freshly migrated database.

**Extension minimums are policy.** The manifest's `extensions` section is
`extensionMinimums` in `go/internal/schemacontract/chain_test.go`, not the versions of the
database the generator happens to run on — a newer local image moves no pin, and an
extension an image brings along (`timescaledb_toolkit` on the `-ha` image) is not pinned.
A pin moves by editing that map in the change that moves `db-image/Dockerfile` to the
version it names. A migration that creates an extension needs an entry there too; the
generator refuses to run without one. `TestManifestExtensionsAreTheDeclaredMinimums`
keeps the manifest and the map alike.

### A migration with a row threshold

The runner applies each file in one transaction, so `CREATE INDEX CONCURRENTLY` cannot run
there, and a plain `CREATE INDEX` or `VALIDATE CONSTRAINT` holds its lock on the table to the
commit while it reads the whole heap (`SHARE` for a build: readers go on, writers wait). Such a
file does the work inline below a row threshold of the table and above it leaves it to an
out-of-band runbook in its header, with a WARNING (115, 140, 171, 172, 173, 175, 176, 182,
184–187). **A file that takes `context_blocks` in `SHARE` or stronger takes it before it locks any
other existing table that strongly:** since #706 a guard batch of another instance holds
`ROW EXCLUSIVE` on `context_blocks` from the start and then reads the embedding register and the
block types and writes its audit rows, so a file that alters one of those tables and builds an
index on `context_blocks` afterwards deadlocks with it (40P01, run with `context_embed_models`: the
batch was the one ended). `LOCK TABLE context_blocks IN SHARE MODE` as the file's first statement is
enough. `TestMigrationsTakeContextBlocksFirst` (`go/migrations/lock_order_test.go`) refuses a file
from 117 on that breaks the rule. A lock on `context_blocks` inside an `IF` or a loop does not count
as the first one, since it may not be taken. The test does not see `DROP INDEX`, `ALTER INDEX` and
`REINDEX`, which name no table, nor a statement built from a variable. Where writers of the second
table take the two in either order, no order of the file is safe: 213 takes both in a loop, waits
for the second for a tenth of `deadlock_timeout` at most and gives both back before it tries again;
such a file is named in `lockOrderTries` of the test. Decide the size with
`ctx_migration_rows(<table>::regclass, <threshold>)` (migration 191), not with
`pg_class.reltuples`, the live-row counter or the file size: each can trail the table — the
estimate of the last `ANALYZE` a table that grew since, a `VACUUM`'s extrapolation all three
together — and the files that copied a `reltuples` query built inline above their thresholds
(issue #399, [operations](operations.md#migration-191-a-threshold-reads-the-current-size-of-a-table)).
The function estimates from the stored statistics, summed over partitions and TimescaleDB
chunks, and lets the estimate decide only "out of band": an estimate at or above the threshold
is the answer, without a read of the table; below it the function counts the rows, stopping at
the threshold. So the value is the exact row count below the threshold, and at or above it the
estimate, or the threshold itself where a count stopped there — what the WARNING prints. It
fails on a missing relation, a relation that is not a table and a threshold below 1, so no
caller reads an error as "small". The pattern:

```sql
SET LOCAL lock_timeout = '3s';

DO $do$
DECLARE
    -- Measured: the build at the threshold and what waits for it
    -- (docs/operations.md, "Migration NNN").
    inline_rows CONSTANT BIGINT := 500000;
    v_def       TEXT;
    v_valid     BOOLEAN;
    v_rows      BIGINT;
BEGIN
    -- A usable index of the name (valid, the definition as PostgreSQL
    -- deparses it) makes the file a no-op; anything else under the name is
    -- left alone with a WARNING.
    SELECT pg_get_indexdef(i.indexrelid), i.indisvalid INTO v_def, v_valid
      FROM pg_class c
      JOIN pg_namespace n ON n.oid = c.relnamespace
      JOIN pg_index     i ON i.indexrelid = c.oid
     WHERE n.nspname = 'public' AND c.relname = 'idx_example';
    IF FOUND THEN
        IF NOT (v_valid AND v_def = 'CREATE INDEX idx_example ON public.context_blocks USING btree (col)') THEN
            RAISE WARNING 'idx_example exists but is not the index of migration NNN (valid=%): %. Runbook in the header of NNN_example.sql.',
                v_valid, v_def;
        END IF;
        RETURN;
    END IF;

    v_rows := ctx_migration_rows('public.context_blocks', inline_rows);
    IF v_rows >= inline_rows THEN
        RAISE WARNING 'idx_example is missing at % rows: build it out of band (CREATE INDEX CONCURRENTLY, runbook in the header of NNN_example.sql); the schema-contract manifest stays red until then.',
            v_rows;
        RETURN;
    END IF;

    CREATE INDEX idx_example ON context_blocks (col);
END
$do$;
```

Name the table with its schema, as the index check does; compare with `>=` (the function
returns the threshold itself for a larger table it had to count). The function takes `ACCESS
SHARE` on each relation it measures and releases it at once, so it waits only behind an `ACCESS
EXCLUSIVE` holder, up to the file's `lock_timeout`; its count holds `ACCESS SHARE` to the commit,
as any read. The count reads at most the threshold's live rows. It runs wherever no estimate says
"above": before an inline build, which reads the whole heap anyway, and also where the count
itself then reaches the threshold and the file goes out of band. On a hypertable under writes the newest chunk is
mostly not analysed yet, so the function counts, and the count holds `ACCESS SHARE` on every
chunk (a slot of `max_locks_per_transaction` each).

**Rows, not the heap.** An inline build or validation reads every page of the heap, dead or
empty; the function counts live rows. A table whose heap is far larger than its rows (mass
deletes or updates) passes as small and makes the file read its size — say so in the file's
header and in its operations section, with the advice to compact such a table out of band
(`pg_repack`, or `VACUUM FULL` in a maintenance window) or to build its index by the runbook
before the upgrade: `VACUUM` empties such pages but returns only those that trail the heap
(numbers in [operations](operations.md#migration-191-a-threshold-reads-the-current-size-of-a-table)).

`TestMigrationsDecideSizeWithTheRowsFunction` (`go/migrations`) refuses a migration from 191 on
whose code decides a size itself, also beside a call of the function. It reads the file as the
PostgreSQL lexer does — comments separate tokens and nest, a `--` comment ends at a line feed or a
carriage return, a quote ends where PostgreSQL ends it —
and reads the content of every string and dollar-quoted body again as SQL, so dynamic SQL counts;
a body after `DO` or `AS` holds statements of its own, while a `;` inside any other string ends no
statement. Refused:

- `pg_relation_size`, `pg_total_relation_size`, `pg_table_size` and `pg_indexes_size`; the
  statistics views `pg_stat_[xact_]{all,user,sys}_tables`; the statistics functions that count a
  table's tuples (`pg_stat_get_live_tuples`, `pg_stat_get_dead_tuples`,
  `pg_stat_get_[xact_]tuples_{inserted,deleted}`, `pg_stat_get_ins_since_vacuum`,
  `pg_stat_get_mod_since_analyze`); the TimescaleDB estimates and sizes of a hypertable
  (`approximate_row_count`, `hypertable_size`, `hypertable_detailed_size`,
  `hypertable_approximate_size`, `hypertable_approximate_detailed_size`, `hypertable_index_size`,
  `chunks_detailed_size`); and `EXPLAIN` as a command, the planner's estimate (followed by its
  options or the statement it plans; a column named `explain` is none);
- `reltuples` and `relpages` in a statement that names `pg_class`, or qualified by a name that is
  no relation of the statement (`r.reltuples`, `(r).reltuples`: a row variable, whatever filled
  it). A column of that name in a user table is no read of the catalog: unqualified, or qualified
  by the table, its alias or the row of a `FOR … IN` over it in the same statement;
- a `SELECT count(*)` of every row of one table, or the PL/pgSQL assignment `v := count(*) FROM t`
  that PostgreSQL evaluates as one (with `INTO`, an alias or a cast, without
  `WHERE`, join or grouping — a clause word after the table is no alias of it; an `ORDER BY`,
  `LIMIT` or `OFFSET` on the count's one row, in parentheses or not, bounds nothing), which reads the
  whole table. A count stopped at the threshold in a subquery, as the function counts, passes;
  whether a table has rows at all is an `EXISTS`.

A size the file only reports passes: a read inside a `RAISE` (its message, arguments and `USING`
options) or a `COMMENT ON` cannot steer the file. The same read anywhere else is refused, an
assignment included — the lint follows no variable to its readers, so a size the WARNING prints
goes into the `RAISE` itself:

```sql
RAISE WARNING 'idx_example is missing at % rows (heap %): build it out of band ...',
    v_rows, pg_size_pretty(pg_relation_size('public.context_blocks'));
```

A later file may redefine `ctx_migration_rows(regclass, bigint)` at its top level and read inside
its body: that exact signature (the types also as `pg_catalog.regclass`, `int8` or the quoted
catalog names `"regclass"`, `"int8"`), the name unqualified or under `public`, from `CREATE` to the end
of its body (a closed string after `AS`, `BEGIN ATOMIC` to its `END` — a `begin` used as a name
opens nothing —, `RETURN` to the end of the statement). An overload is another function, and its body is checked, as is a definition inside a
`DO` block, a string or another routine's `BEGIN ATOMIC` body.

The lint has named limits. It refuses the reads above as a file spells them; a size read it does
not name passes. It does not see a name spelled to get past it — an escape in an `E''` string or
a `U&` identifier, a name concatenated from strings, a catalog column renamed by a column alias
list — nor a read it would have to follow through the file: a copy of `pg_class` in a table the
file creates, a view or function the file defines, a count with further columns or a table name
built from strings. Nor does it resolve the scopes of SQL: a column named `raise` after `THEN` or
`ELSE` in a `CASE` expression is taken for a `RAISE` that reports, and a read after it passes; an
alias anywhere in a statement counts as a relation of all of it, so a subquery alias named like a
row variable hides that row's `r.reltuples`, which passes; and a statement that names `pg_class`
counts every `relpages` and `reltuples` in it, so a user table's column beside a join on
`pg_class` is refused (split the statement).
`reviewedForms` in `threshold_test.go` lists each form with its decision (issue #493).
