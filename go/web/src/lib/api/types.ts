// Hand-maintained wire types (design 04-§2.5) — no OpenAPI spec exists, the
// Go-side JSON golden tests are the drift anchor. One source comment per type.

// Source: go/internal/handler/whoami.go (whoamiResponse),
// pinned by TestWhoamiGoldenShape.
export interface WhoamiResponse {
  success: true
  label: string
  home_scope: string
  read_scopes: string[]
  admin: boolean
  // Modell-C tenant identity (060): owning tenant UUID + per-tenant role
  // (owner|admin|member). Orthogonal to the server-global `admin` flag — the
  // gate uses both to tell server-admin from tenant-admin.
  tenant_id: string
  role: string
  // The caller's OWN key id (not a secret — neither hash nor plaintext). Used
  // for the Self-Revoke-Schutz (design/05 §7.5): the row of the current key is
  // marked so its revoke control is disabled. Additive read, no migration.
  api_key_id: string
  // The UUID of the person the calling key belongs to (OAuth F2, migration 095).
  // Not a secret and NOT an authorisation input (INV-B) — used only to group a
  // person's keys in the identity UI. OPTIONAL + additive like `capabilities`:
  // absent on a pre-F2 server (an old ctx_auth without the column). Additive read.
  principal_id?: string
  // The owning tenant's human-readable identity (059 context_tenants), resolved
  // by a LEFT JOIN on the key's tenant_id (design/06 N9 / D1) so the header can
  // show a name instead of the bare UUID. Both degrade to "" when the key has
  // no tenant row. Additive read, no migration.
  tenant_slug: string
  tenant_display_name: string
  // Achse-04 feature gates (design 04 §3.2 B9 / §4.1.3, wave U04). Server-sent
  // (handler/whoami.go whoamiCapabilities — since v4.3.0 statically true; a
  // later per-tenant gate only changes the VALUE) and folded into the derived
  // caps (capabilitiesFor → viewWorkflow) so nav visibility needs no async
  // fetch. OPTIONAL + additive: absent on a pre-v4.3.0 server ⇒ every gate
  // false ⇒ dark-launch (routes reachable, section/tile hidden). The flat
  // `capabilities` bag IS the final wire shape (B9's `workflow:{enabled}`
  // sketch was superseded by the shipped Go struct; single read site:
  // capabilitiesFor).
  capabilities?: {
    /** The issue/board workflow surface is enabled for this key's tenant. */
    workflow?: boolean
    /**
     * The gateway policy (handler/whoami.go WhoamiModelAPI, design/05 §4.6,
     * wave W05-01) — server data, folded into capabilitiesFor → viewModelApi /
     * mintModelKeys. Durations are whole seconds straight from the server's
     * settings (gateway.key_max_lifetime_app, gateway.key_rotation_grace,
     * gateway.key_expiry_warn); the SPA carries no copy of them. OPTIONAL +
     * additive: absent on a pre-W05-01 server ⇒ both caps false below
     * server-admin. The server enforces minting on its own (V-01-c).
     */
    model_api?: {
      /** gateway.enabled. */
      enabled: boolean
      /** gateway.tenant_self_service — opens minting to tenant-admins only with `enabled`. */
      self_service: boolean
      /** Default and ceiling of a new app key's expiry; 0 = no ceiling. */
      key_max_lifetime_s: number
      /** Default grace of a rotation: how long the predecessor key stays valid. */
      rotation_grace_s: number
      /** Window before expiry in which a key reads as expiring (display only — status is server-side). */
      expiry_warn_s: number
    }
  }
  // Per-Session CSRF-Synchronizer (design 05 §4.4, OAuth R4). NUR am Cookie-
  // Pfad gesetzt (whoami.go, omitempty) — Header-Credential-Calls sehen das
  // Feld nie. OPTIONAL + additiv wie `capabilities`; der SPA hält den Wert
  // in-memory und sendet ihn als X-CSRF-Token bei Mutationen.
  csrf_token?: string
  // The write side and the per-request scope narrowing (Achse 02 C-1,
  // handler/whoami.go). OPTIONAL + additive: absent on an older server; the
  // SPA reads none of them (it sends no narrowing).
  /** Effective write set, home scope first; a narrowed request's write scope alone, or []. */
  write_scopes?: string[]
  /** The key's stage-then-confirm opt-in (migration 090). */
  confirm_writes?: boolean
  /** The request's narrowing (X-Context-Read-Scopes / X-Context-Write-Scope), null when unnarrowed. */
  narrowed?: { read: string[]; write: string } | null
  /** query.rate_limit_write after the settings overlay of the key's home scope; 0 = unlimited. */
  rate_limit_write?: number
  /** The key's scope_narrowing (migration 198): 'optional' | 'required'. Bare string for forward-compat. */
  scope_narrowing?: string
}

/** Effective-value provenance (handler/settings.go apiSource). `install`: the
 * installation's default, which dream.enabled (migration 192) and
 * search.leave_out_never_ranked (migration 218) carry. */
export type SettingSource = 'default' | 'env' | 'db' | 'install'

// Source: go/internal/handler/settings.go (settingView). `type` is the
// registry typeName (string|int|float|bool|protocol|think|seconds|hours|
// timezone|scopes — config/describe.go); `mutability` is hot|restart|
// coupled|coupled:embed-cache (config/registry.go). Unknown values of either
// must degrade to a read-only rendering (forward compatibility).
export interface SettingView {
  key: string
  env_var?: string
  type: string
  mutability: string
  value: unknown
  source: SettingSource
  default: unknown
  sensitive?: boolean
  /** Registry description (config.keyDescriptions) — UI hint + search corpus. */
  description?: string
  /** mcp.instructions only (#315): the comparison with the wording ctx ships. */
  instructions?: McpInstructionsView
  /**
   * The rows the tenant keeps on a key of which the strictest row holds for
   * the whole tenant (#597); absent on every other key and without a row.
   */
  tenant_rows?: TenantRow[]
}

// Source: go/internal/handler/settings_scope.go (tenantRowView).
export interface TenantRow {
  scope: string
  value: unknown
  in_effect: boolean
}

// Source: go/internal/config/mcpinstructions.go (ShippedInstructions).
export interface ShippedInstructions {
  id: number
  since: string
  text: string
}

// Source: go/internal/handler/settings.go (mcpInstructionsView).
export interface McpInstructionsView {
  /** What the next initialize answer carries. */
  state: 'off' | 'shipped' | 'custom'
  /** The configured text equals no shipped wording. */
  custom: boolean
  /** The shipped wording the configured text equals (absent = none). */
  matches?: number
  /** The wording this ctx release ships. */
  current: ShippedInstructions
  /** For a custom text written through the settings API: the shipped wording current at the write. */
  base?: ShippedInstructions
  changed_since_base: boolean
  /** Every wording ctx has shipped, oldest first. */
  history: ShippedInstructions[]
}

// Source: go/internal/handler/settings.go (HandleList).
export interface SettingsListResponse {
  success: true
  settings: SettingView[]
}

// Source: go/internal/handler/settings.go (HandlePut).
export interface SettingPutResponse {
  success: true
  key: string
  value: unknown
  source: SettingSource
  previous: { value: unknown; source: SettingSource }
  warnings: string[]
  /** PUT of mcp.instructions or mcp.instructions_enabled: the comparison after the write. */
  instructions?: McpInstructionsView
}

// Source: go/internal/handler/settings.go (HandleDelete).
export interface SettingDeleteResponse {
  success: true
  key: string
  value: unknown
  source: SettingSource
  /** On a guarded sensitivity key: what the value fell to, rows that cannot be read. */
  warnings?: string[]
  /** DELETE of mcp.instructions or mcp.instructions_enabled: the comparison after the write. */
  instructions?: McpInstructionsView
}

// Source: go/internal/handler/health.go (healthResponse) — the /api/status
// health block reuses the public /health shape. Service values are ok|error;
// overall status is ok|degraded|unhealthy.
export interface HealthStatus {
  status: string
  services: Record<string, string>
}

// effective_state is a CLOSED set (source: pool.go BackendStatus). profile-disabled
// (092, U01-W2) = an active disable-profile holds the backend out of every chain;
// precedence disabled > profile-disabled > cooldown > active.
export type BackendEffectiveState = 'active' | 'disabled' | 'profile-disabled' | 'cooldown'

// Source: go/internal/backends/pool.go (BackendStatus), surfaced via
// /api/status. trust is one of full-trust|no-credentials|non-personal|public.
// last_error_class is the sanitized error class (never a raw URL/body).
// disabled_by_profiles names the active profiles disabling this backend.
export interface BackendStatus {
  id: string
  name: string
  trust: string
  locality: string
  roles: string[]
  priority: number
  enabled: boolean
  effective_state: BackendEffectiveState
  disabled_by_profiles?: string[]
  cooldown_remaining_s: number
  consecutive_fails: number
  last_error_class?: string
  last_ok?: string
}

// Source: go/internal/backends/backend.go (ModelSpec) — a model_map value is
// either a bare model-id string (short form) or this object. backend-list
// always reads it back as the object form.
export interface ModelSpec {
  model: string
  params?: Record<string, unknown>
}

// Source: go/internal/handler/backends_manage.go (backendView) — the full
// editable backend as read back from backend-create/update/list. The resolved
// api key is NEVER serialized (json:"-"); api_key_ref is the secret name.
// model_map keys are role names plus the special "default".
export interface BackendView {
  id: string
  name: string
  base_url: string
  protocol: string
  provider_class: string
  // Absent on backend-list rows the caller cannot write (a tenant-admin's view
  // of _global rows): the operator's secret names stay with the operator, as
  // in /api/secrets. Present (possibly '') on every writable row.
  api_key_ref?: string
  trust: string
  locality: string
  // Tenant scope of the row (062, Modell C; server emits it in backendView).
  // Drives the client-side writability split (T37): a tenant-admin SEES
  // _global rows but may only mutate rows of its own scope — reorder must
  // send exactly the writable subset or the server answers a uniform 422.
  scope: string
  roles: string[]
  model_map: Record<string, ModelSpec>
  timeouts: Record<string, number>
  num_ctx: number
  priority: number
  enabled: boolean
  extra_headers: Record<string, string>
  extra_body: Record<string, unknown>
  limits: Record<string, unknown>
  metadata: Record<string, unknown>
  // disable_profiles is the config-time disable-profile MEMBERSHIP (092, U01-W4):
  // the full set of profile names this backend belongs to, incl. inactive ones.
  // Distinct from disabled_by_profiles (the ACTIVE subset holding it out of the
  // chain right now). The W6 BackendDialog checkbox section reflects this field;
  // omitted by the server when empty (attachDisableProfiles).
  disable_profiles?: string[]
}

// Source: go/internal/handler/backends_manage.go (backend-list) — backendView
// merged with the live pool status by id; the status keys are renamed off
// BackendStatus (cooldown_remaining_s, last_error vs last_error_class).
export interface BackendListItem extends BackendView {
  effective_state: BackendEffectiveState
  disabled_by_profiles?: string[]
  cooldown_remaining_s: number
  consecutive_fails: number
  last_error?: string
  last_ok?: string
}

// Source: go/internal/handler/backends_manage.go (backendSpec) — the create/
// update patch. UPDATE semantics: an omitted scalar key keeps its value; an
// explicit `roles:[]` / `model_map:{}` CLEARS it (server reads raw-key
// presence). confirm_trust_elevation is added by the client wrapper, not here.
export interface BackendSpec {
  name?: string
  base_url?: string
  protocol?: string
  provider_class?: string
  api_key_ref?: string
  trust?: string
  locality?: string
  roles?: string[]
  model_map?: Record<string, ModelSpec | string>
  num_ctx?: number
  priority?: number
  enabled?: boolean
  // disable_profiles (092, U01-W4) rides on backend-update: profile NAMES the
  // server resolves to ids and syncs into the join. Raw-key presence semantics
  // like the rest of the patch — an absent key leaves membership untouched, an
  // explicit [] clears ALL memberships of this backend.
  disable_profiles?: string[]
  // metadata REPLACES the whole stored object when present (applySpec) — an
  // update patch must merge the previous metadata in (backendDiff does).
  metadata?: Record<string, unknown>
}

// Source: go/internal/handler/backends_embed_equiv.go. The cosine probe that
// earns metadata.embed_equivalence_verified for an external embed backend
// (validate.go hard 422). Always HTTP 200 — config/wire failures land in
// `failure` with verified:false. metadata_patch is present ONLY on verified
// and is merged verbatim into the save payload by the dialog.
export interface EmbedEquivalenceResult {
  success: true
  probe: 'embed-equivalence'
  verified: boolean
  failure?: string
  reference?: { id: string; name: string; model: string }
  candidate?: { name: string; model: string }
  samples?: { label: string; cosine: number }[]
  min_cosine?: number
  threshold?: number
  metadata_patch?: Record<string, unknown>
}

export interface BackendListResponse {
  success: true
  backends: BackendListItem[]
}

// create/update share this shape; warnings carries the F3 validateRoles
// advisories (non-core role, dream-on-local), present only when non-empty.
export interface BackendMutateResponse {
  success: true
  backend: BackendView
  warnings?: string[]
}

export interface BackendDeleteResponse {
  success: true
  deleted: string // the deleted backend's name, not its id
}

// Source: backend-reorder (atomic chain rewrite). The server renumbers all
// priorities in one transaction, guarded by the client's `expected` snapshot —
// a concurrent edit becomes HTTP 409 (stale) instead of a silent overwrite.
// The client reconciles via backend-list, so the body carries no list.
export interface BackendReorderResponse {
  success: true
}

// Source: go/internal/handler/backends_manage.go (backend-test). Always HTTP
// 200 even when unreachable — the verdict is in the body. checks is a free map
// of probe-name → status string; openrouter is present only for that class.
// models and window answer probe "models" (backends_probe_models.go): one real
// request per model of the row, and the window of its synthesis model (absent
// on a row without that role).
export interface BackendTestResult {
  success: true
  reachable: boolean
  latency_ms: number
  checks: Record<string, string>
  models?: BackendModelCheck[] | null
  window?: BackendWindowReport
  openrouter?: {
    credits_remaining?: number
    usage_usd?: number
    zdr_endpoints?: number
  }
}

/** One model of the row as its server answered it (handler modelCheck). */
export interface BackendModelCheck {
  /** the name the request carried */
  model: string
  /** model_map names the row's extra_body.model replaced on the wire */
  replaces?: string[]
  kind: 'chat' | 'embed'
  roles: string[]
  /** "ok" or "error: <class>" */
  check: string
  /** set on a failed request whose server lists its models */
  served?: boolean
  served_models?: string[]
}

/** The context window of the row's synthesis model (handler windowReport). */
export interface BackendWindowReport {
  declared: number
  tokens: number
  source?: string
  reason?: string
  limit?: number
  fallback: number
  served_models?: string[]
  /** an openrouter row without num_ctx: its best provider's window per
   *  request, 0 = none (reason off | no_provider_window) */
  auto?: { tokens: number; reason?: string }
}

// Source: go/internal/handler/status.go (dreamStatus). mode is on|throttled|
// off; the queue fields are dream.QueueStats verbatim; last_cycle_at is the
// last dream-cycle LLM call.
export interface DreamStatus {
  mode: string
  throttle_interval_s: number
  pickable_now: number
  in_cooldown: number
  never_dreamed: number
  awaiting_embed: number
  incoming_1h: number
  incoming_6h: number
  next_pending_at: string | null
  last_cycle_at: string | null
}

// Source: go/internal/dream/dream.go (BackoffLevel) — one occupied
// dream_eval_count level of the corpus maturity distribution.
export interface DreamBackoffLevel {
  eval_count: number
  blocks: number
  cooldown_hours: number
}

// Source: go/internal/dream/dream.go (BackoffStats) — the active re-dream
// back-off policy plus the per-eval-count maturity distribution the CLI
// renders as the `ctx dream stats` histogram.
export interface DreamBackoffStats {
  mode: string
  factor: number
  grace: number
  min_hours: number
  cap_hours: number
  inert_offset: number
  max_eval_count: number
  truncated: boolean
  levels: DreamBackoffLevel[]
}

// Source: go/internal/handler/context_manage.go (handleDreamStats) — the
// dream-stats manage action answer. queue duplicates the status frame's
// DreamStatus counters and is not consumed by the web; backoff + the coverage
// counters are what the back-off histogram renders.
export interface DreamStatsResponse {
  success: true
  action: 'dream-stats'
  total_blocks: number
  dream_checked: number
  dream_links: number
  coverage_pct: number
  unchecked: number
  pending_recheck: number
  backoff: DreamBackoffStats
}

// Source: go/internal/handler/context_manage.go (handleDreamBackoffRestamp) —
// the dream-backoff-restamp manage action answer: how many block cooldown
// stamps were recomputed under the current policy, and how many were left
// alone because they carry a transient (minutes-scale) claim stamp.
export interface DreamBackoffRestampResponse {
  success: true
  action: 'dream-backoff-restamp'
  restamped: number
  skipped_transient: number
}

// Source: go/internal/handler/status.go (llm24hRow) — telemetry aggregate, NO
// prompt/response bodies.
export interface LLM24hRow {
  backend: string
  pipeline: string
  calls: number
  avg_ms: number
  errors: number
  prompt_tokens: number
  completion_tokens: number
}

// Source: go/internal/handler/status.go (activityStatus) — Wave-G host idle
// signal; the whole field is null until the agent pushes.
export interface ActivityStatus {
  host: string
  idle_ms: number
  updated_at: string
}

// =============================================================================
// Dispatch status surfaces (inference-scheduler MW12/MW12b, design/05 §4.5).
// TWO deliberately distinct wire shapes (K13 exposure doctrine), drift-anchored
// to go/internal/handler/status_dispatch.go (dispatchStatus / dispatchTenant-
// Status), pinned by TestStatusGoldenKeys + status_dispatch_test.go:
//   - DispatchStatus (server-admin): the FULL registry snapshot incl. per-fair-
//     key bucket detail, wait aggregates, preempt/aged counters, embed-token
//     rollup and the P6 last-run timestamps.
//   - DispatchTenantStatus (tenant-admin): the coarsened occupancy view. It
//     carries NO fair_key field at all — a foreign principal is structurally
//     unreachable through it (F-B3). `depth` is the coarsened waitQ bucket, NOT
//     a live count; there is deliberately no exact foreign-load number.
// =============================================================================

// Source: status_dispatch.go (dispatchWait) — one class's wait aggregate. All
// *_ms are integer milliseconds; oldest/p95/max come off the MW7 K=512 ring.
export interface DispatchWait {
  waiting: number
  oldest_wait_ms: number
  p95_wait_ms: number
  max_wait_ms: number
  samples: number
}

// Source: status_dispatch.go (dispatchPreempt) — per-target preemption counters
// (since boot) + the last/max release latency. SERVER-ADMIN only.
export interface DispatchPreempt {
  preempts_total: number
  wasted_ms_total: number
  release_ms_last: number
  release_ms_max: number
  forced_releases_total: number
  aged_admits_total: number
  aged_preempts_total: number
}

// Source: status_dispatch.go (dispatchBucket) — per-fair-key detail. SERVER-
// ADMIN ONLY: fair_key is principal identity (HomeScope, or _consumer:<id> for
// an external consumer bucket) and NEVER appears in the tenant shape. `class`
// names the queue of the bucket (external_bulk: the XB queue, A03-W9).
export interface DispatchBucket {
  fair_key: string
  tenant_id: string
  class: 'interactive' | 'external' | 'external_bulk'
  waiting: number
  oldest_wait_ms: number
  inflight: number
  tokens: number
  charges: number
}

// Source: status_dispatch.go (dispatchEmbedTokens) — the D1(a) embed-token
// metric: summed prompt_tokens of the embed pipelines per target over 24h.
export interface DispatchEmbedTokens {
  target: string
  prompt_tokens: number
}

// Source: status_dispatch.go (dispatchExternalRejects) — one external class's
// refusals per reason (A03-W3; per class since A03-W9): the cap ladder and
// "target does not offer".
export interface DispatchExternalRejects {
  cap: number
  not_offered: number
}

// Source: status_dispatch.go (dispatchTarget) — one backend target's live
// occupancy + wait/preempt aggregates + per-fair-key buckets. SERVER-ADMIN.
// `held` counts internal AND external slot-holding leases (held_internal +
// held_external, both external classes); the external fields are the A03-W3
// partition view — external/external_rejects for XU, external_bulk/
// external_bulk_rejects for XB (A03-W9).
export interface DispatchTarget {
  origin: string
  slots: number
  preempt_background: boolean
  herald_scope: string
  held: number
  inflight: number
  // A03-W10: the part of `held` that settles — released after its run ended,
  // still booked for the target's abort_settle_ms (the engine still runs it).
  settling: number
  held_internal: number
  held_external: number
  inflight_internal: number
  internal_reserved: number
  external_offered: boolean
  external_capacity: number
  external: DispatchWait
  external_rejects: DispatchExternalRejects
  external_bulk: DispatchWait
  external_bulk_rejects: DispatchExternalRejects
  interactive: DispatchWait
  background: DispatchWait
  preempt: DispatchPreempt
  buckets: DispatchBucket[]
}

// Source: status_dispatch.go (dispatchStatus) — the FULL server-admin registry
// view. Present ONLY on a server-admin response (null for a tenant-admin).
export interface DispatchStatus {
  enabled: boolean
  enforcing: boolean
  demand: number
  reaps_total: number
  class_downgrades: number
  class_unauthorized: number
  principal_conflicts: number
  uncharged_calls: number
  ops_total: number
  max_op_ms: number
  last_guard_at: string | null
  last_digest_at: string | null
  last_overview_at: string | null
  embed_tokens: DispatchEmbedTokens[]
  targets: DispatchTarget[]
}

// Source: status_dispatch.go (dispatchTenantTarget) — the coarsened per-target
// occupancy a tenant may see. `depth` is 'leer' | 'niedrig' | 'hoch' (a
// coarsened waitQ bucket, NEVER an exact foreign count); own_* is the caller's
// OWN fairness bucket. There is deliberately NO fair_key / foreign-count field.
export type DispatchDepth = 'leer' | 'niedrig' | 'hoch'
export interface DispatchTenantTarget {
  origin: string
  busy: boolean
  depth: DispatchDepth
  own_waiting: number
  own_inflight: number
  own_oldest_wait_ms: number
}

// Source: status_dispatch.go (dispatchTenantStatus) — the coarsened tenant view.
// Present ONLY on a tenant-admin response (null for a server-admin).
export interface DispatchTenantStatus {
  targets: DispatchTenantTarget[]
}

// Source: go/internal/handler/status.go (statusResponse),
// pinned by TestStatusGoldenKeys. Exactly ONE of dispatch / dispatch_tenant is
// non-null per response: a server-admin gets the full `dispatch`, a tenant-admin
// gets the coarsened `dispatch_tenant` (so a tenant response can never carry a
// foreign fair_key, F-B3). Both null when no dispatch source is wired.
export interface StatusResponse {
  success: true
  as_of: string
  health: HealthStatus
  backends: BackendStatus[]
  dream: DreamStatus
  llm_24h: LLM24hRow[]
  llm_24h_complete: boolean
  // Disable-profile registry line (U01-W7), replacing the retired
  // gaming:{active} field. PRESENT on the server-admin path, ABSENT on the
  // per-tenant path (the Go field is *[]statusProfile,omitempty — the tenant
  // snapshot stays nulled, N8), hence optional. The status page guards `?? []`.
  profiles?: StatusProfile[]
  activity: ActivityStatus | null
  dispatch?: DispatchStatus | null
  dispatch_tenant?: DispatchTenantStatus | null
  // Guard review-queue push (needs_review pipeline W2): PRESENT on BOTH paths
  // (global counts for server-admin, home-scope-filtered for tenant-admin) —
  // absent only when the server-side read degraded. The /guard page is the
  // consumer surface; a status tile may ride this later.
  guard_review?: GuardReviewStatus | null
  // RC-1 wave S6 (design/05 §4.5, Weg A): guard_review's READ-scope twin — one
  // row per scope the caller may READ, keyed by scope name. It exists because
  // the /guard LIST filters on ReadScopes while guard_review above counts the
  // HOME scope alone, so a guard decision in a non-home read scope moves the
  // list without moving that counter. The /guard live channel therefore
  // compares THIS vector, not guard_review. ABSENT (not empty) when the caller
  // has no read scopes or the server's generation went stale — an absent
  // section must render '—', never '0'.
  guard_review_by_scope?: Record<string, GuardReviewStatus>
}

// Source: go/internal/handler/status.go (guardReviewStatus), pinned by
// TestStatusGoldenKeys. Counts per flagged state + the oldest updated_at over
// the flagged set (aging signal; null = empty queue).
export interface GuardReviewStatus {
  needs_review: number
  near_duplicate: number
  possible_duplicate: number
  oldest_updated_at: string | null
  // RC-1 wave S1: when the shared per-tick generation behind these counts was
  // last built SUCCESSFULLY. Optional (a section built without a generation
  // carries none); the server drops the whole section once the stamp exceeds
  // three tick intervals, so a present stamp is bounded-stale, never ancient.
  built_at?: string
}

// Source: go/internal/handler/status.go (statusProfile). The slim per-tick shape
// of one disable-profile: NO member names / description (those load on-demand
// via disable-profile-list, §4.5-5). scope is the splice key alongside name
// (name is unique only per scope, AM-5); member_count is the total membership.
export interface StatusProfile {
  name: string
  scope: string
  label: string
  active: boolean
  member_count: number
}

// Source: go/internal/handler/events.go (statusEvent) — the SSE `status` event
// payload: the StatusResponse minus `backends` (its own `backends` event) and
// `success`. The client merges it onto the held StatusResponse (one render
// path shared with the GET /api/status poll fallback).
export interface StatusEvent {
  as_of: string
  health: HealthStatus
  dream: DreamStatus
  llm_24h: LLM24hRow[]
  llm_24h_complete: boolean
  // The SSE stream is server-admin-only, so profiles is always carried (a plain
  // array, never omitted, unlike the poll shape's optional field).
  profiles: StatusProfile[]
  activity: ActivityStatus | null
  // The SSE stream is SERVER-admin only (events.go RequireAdmin), so it carries
  // the FULL `dispatch` section — never the coarsened tenant shape. Absent on a
  // pre-MW12 server (⇒ the tile simply hides).
  dispatch?: DispatchStatus | null
}

// Source: go/internal/handler/llmlog.go (llmlogError) — class + length-capped
// detail; NEVER a full prompt body.
export interface LLMLogError {
  class: string
  detail: string
}

// Source: go/internal/handler/llmlog.go (llmlogEntry),
// pinned by TestLLMLogGoldenKeys. NO prompt/response bodies — the list is
// body-free by invariant (TestLLMLogNoPrompts); bodies live only behind the
// per-id LLMLogDetail fetch. The three dispatch-telemetry columns (MW10/091)
// are pure Lease measurands: queue wait in ms, the admission class the row ran
// under, and the abort cause (only background rows ever carry one). All three
// are null on a pre-scheduler / lease-free row.
export interface LLMLogEntry {
  id: string
  created_at: string
  pipeline: string
  model: string
  backend: string
  duration_ms: number | null
  error: LLMLogError | null
  prompt_tokens: number | null
  completion_tokens: number | null
  cost_usd: number | null
  queue_wait_ms: number | null
  dispatch_class: string | null
  dispatch_abort: string | null
  // C2 W06-17: the model consumer of a /v1 row (GET /api/llmlog?consumer_id=); null on internal rows.
  consumer_id: string | null
}

// Source: go/internal/handler/llmlog.go (HandleLLMLog).
export interface LLMLogResponse {
  success: true
  entries: LLMLogEntry[]
}

// The reason a detail body is absent (llmlog.go bodyPresent/bodySealed/
// bodyEvicted/bodyBodyless): 'present' = bodies returned; 'sealed' =
// credentials-class row, bodies never stored (E4 no-shadow-corpus); 'evicted' =
// retention NULLed once-stored bodies (llmlog.EvictBodies); 'bodyless' = the
// pipeline never records a wire body (embed/translate/backfill, rejection
// lines) — nothing was removed (llmlog W1). The UI shows WHY, not a blank card.
export type LLMLogBodyState = 'present' | 'sealed' | 'evicted' | 'bodyless'

// Source: go/internal/handler/llmlog.go (llmlogDetail),
// pinned by TestLLMLogDetailGoldenKeys. The ONLY llmlog shape that MAY carry the
// M025 prompt/reply bodies — and ONLY per-id, behind the gated GET
// /api/llmlog/{id} (server-admin any row; tenant-admin only its own keys' rows,
// uniform 404 otherwise). The three bodies are null unless body_state==='present'.
export interface LLMLogDetail {
  id: string
  created_at: string
  pipeline: string
  model: string
  backend: string
  required_sensitivity: string
  body_state: LLMLogBodyState
  request_system: string | null
  request_user: string | null
  response_content: string | null
}

// Source: go/internal/handler/llmlog.go (HandleLLMLogDetail happy path). An
// unknown or foreign id answers 404 {success:false,error:'not found'} (raised as
// ApiError, no existence oracle) — never this shape.
export interface LLMLogDetailResponse {
  success: true
  detail: LLMLogDetail
}

// Source: go/internal/store/sealbox.go (SecretMeta) + handler/sealbox.go
// (secretView). Write-only by design: NO ciphertext, nonce, value or
// fingerprint is ever returned (pinned by the server response-scan test).
// rotated_at is omitempty (absent until first rotation); referenced_by is
// always present and carries BOTH reference types since 04-W5: a settings key
// verbatim ("server.db_password" — the six *.api_key keys this line used to
// name retired with their tuples) and a backend pool row under the "backend:"
// prefix ("backend:openrouter"). splitSecretRefs (lib/backends.ts) is the one
// place that takes the list apart.
export interface SecretMeta {
  name: string
  key_version: number
  created_at: string
  rotated_at?: string
  referenced_by: string[]
}

// Source: go/internal/handler/sealbox.go (HandleList).
export interface SecretListResponse {
  success: true
  secrets: SecretMeta[]
}

// Source: go/internal/handler/sealbox.go (HandlePut). action distinguishes a
// first insert from a re-encrypt of an existing name.
export interface SecretPutResponse {
  success: true
  name: string
  action: 'create' | 'rotate'
}

// Source: go/internal/handler/sealbox.go (HandleDelete). A 409 (still
// referenced) instead carries {success:false, error, referenced_by} and is
// surfaced as ApiError — the referenced_by list is read off the error path.
export interface SecretDeleteResponse {
  success: true
  name: string
  deleted: true
}

// =============================================================================
// Server-Admin / Multi-Tenant manage types (design 04 §2/§3, Wave A1).
// Drift anchor = the Go structs + manage handlers cited per type. ADDITIVE —
// nothing above this line is touched. NOTE for TK1 (lib/api/keys.ts): A1 owns
// exactly the symbols below; keys.ts must not redeclare any of them.
// =============================================================================

// Source: go/internal/store/tenant.go:104 (Tenant) — a row in context_tenants,
// the owner/management register (059). NO live counts and NO scope LIST are
// carried here (tenant-get returns this verbatim, store/tenant.go:190); a tenant
// owns 0..N scopes, read separately. status is the 059 CHECK domain.
// max_scopes/max_keys are the BE5 structural Tenant-Limits (design 02): stored in
// context_tenants.metadata JSONB (migration-free, 059) and echoed on tenant-get/
// list/create. null OR absent = unlimited (063 NULL-unlimited contract).
export type TenantStatus = 'active' | 'suspended' | 'offboarding'
export interface Tenant {
  id: string
  slug: string
  display_name: string
  status: TenantStatus
  created_at: string
  updated_at: string
  max_scopes?: number | null
  max_keys?: number | null
}

// Source: go/internal/store/tenant_grants.go:21 (TenantGrant) — one cross-tenant
// READ grant (061): grantee_tenant gains read access to granted_scope, a scope
// owned by ANOTHER tenant. created_by is the api_key_id of the admin who created
// it (nullable — FK ON DELETE SET NULL).
export interface TenantGrant {
  id: string
  grantee_tenant: string
  granted_scope: string
  created_at: string
  created_by: string | null
}

// Source: go/internal/store/block_grants.go:61 (BlockGrant) — one row-level READ
// grant (067): grantee_tenant gains read access to a SINGLE block_id living in
// another scope/tenant. granted_by is the api_key_id of the granting admin
// (nullable — FK ON DELETE SET NULL).
export interface BlockGrant {
  id: string
  block_id: string
  grantee_tenant: string
  granted_by: string | null
  created_at: string
}

// Source: go/internal/backends/quota.go:34 (TenantQuota.OnExceed) + the 063
// CHECK. external_off (the default) degrades a budget-exhausted tenant to local
// backends; block hard-errors.
export type QuotaOnExceed = 'block' | 'external_off'

// Source: go/internal/handler/quota_manage.go:46 (quotaView). SCOPE-keyed, never
// tenant-id-keyed — a tenant has 0..N scopes, each with its own quota row. Two
// branches: a nil policy (no row) renders {scope, enabled:false, unlimited:true};
// a real policy renders the budget fields, where a null cost/calls field is the
// "unlimited for that dimension" state (the *float64/*int pointer was nil).
export interface TenantQuotaView {
  scope: string
  enabled: boolean
  unlimited?: boolean
  daily_cost_usd?: number | null
  monthly_cost_usd?: number | null
  daily_calls?: number | null
  on_exceed?: QuotaOnExceed
}

// Source: go/internal/handler/quota_manage.go:35 (quotaSpec) — the tenant-quota-
// set payload. scope is required; every budget field is optional and null = that
// dimension is unlimited (the server stores a nil *float64/*int). on_exceed
// defaults to external_off, enabled defaults to true (server-side).
export interface QuotaSpec {
  scope: string
  daily_cost_usd?: number | null
  monthly_cost_usd?: number | null
  daily_calls?: number | null
  on_exceed?: QuotaOnExceed
  enabled?: boolean
}

// Source: go/internal/events/audit.go:60 (AuditSample) — one dry-run verdict for
// the N=30 sample gate. credentials/personal are *bool (null = question not
// reached / no verdict).
export interface AuditSample {
  id: string
  title: string
  credentials: boolean | null
  personal: boolean | null
  verdict: string
}

// Source: go/internal/events/audit.go:71 (AuditStatus) — in-memory state of the
// current/last G41 sensitivity-audit run. started_at/finished_at use omitzero;
// last_error/samples are omitempty → all optional on the wire.
export interface AuditStatus {
  running: boolean
  dry_run: boolean
  started_at?: string
  finished_at?: string
  processed: number
  kept_credentials: number
  to_personal: number
  to_internal: number
  no_verdict: number
  discarded: number
  aborted: boolean
  last_error?: string
  samples?: AuditSample[]
}

// Source: go/internal/events/classify.go:44 (ClassifySample) — one pattern hit
// for the dry-run gate; never carries the matched secret.
export interface ClassifySample {
  id: string
  title: string
  kind: string
}

// Source: go/internal/events/classify.go:51 (ClassifyStatus) — in-memory state of
// the current/last G40 credentials-classify run. Same omitzero/omitempty wire
// rules as AuditStatus.
export interface ClassifyStatus {
  running: boolean
  dry_run: boolean
  started_at?: string
  finished_at?: string
  scanned: number
  upgraded: number
  discarded: number
  aborted: boolean
  last_error?: string
  samples?: ClassifySample[]
}

// Source: go/internal/store/scope_overview.go:22 `ScopeOverview` (the A0
// `scope-overview` read-action, design 04 §3 A0) — BUILT and tierServerAdmin-gated
// in the Go backend (handler/scope_overview.go:18 handleScopeOverview). The JSON
// field names are a FROZEN contract pinned by the Go struct's json tags (the store
// doc comment forbids renaming scope/block_count/key_count/tenant_id). Shape:
// per-scope block count (SELECT scope, count(*) ... GROUP BY scope, unscoped) + the
// per-scope api-key count (home_scope ∪ allowed_scopes) + the owning tenant from
// context_tenant_scopes (null for a system scope like '_global' or an unmapped
// Altbestand scope).
export interface ScopeOverview {
  scope: string
  block_count: number
  key_count: number
  tenant_id: string | null
}

// --- Response envelopes (one per manage action; success:true on the happy path,
// every failure shape — incl. {success:false} inside an HTTP 200 — is raised as
// ApiError by apiFetch, api.ts:103). ---

// Source: go/internal/handler/tenant_manage.go:80 (tenant-list).
export interface TenantListResponse {
  success: true
  tenants: Tenant[]
}

// Source: tenant_manage.go:71/:97/:132 — tenant-create/get/update share this.
export interface TenantResponse {
  success: true
  tenant: Tenant
}

// Source: tenant_manage.go:172 (tenant-delete) — `deleted` is the pruned tenant's id.
export interface TenantDeleteResponse {
  success: true
  deleted: string
}

// Source: go/internal/handler/scope_overview.go:31 (scope-overview) — one
// ScopeOverview row per scope across the whole store, server-admin only.
export interface ScopeOverviewListResponse {
  success: true
  scopes: ScopeOverview[]
}

// Source: tenant_manage.go:231 (tenant-grant-list).
export interface TenantGrantListResponse {
  success: true
  grants: TenantGrant[]
}

// Source: tenant_manage.go:216 (tenant-grant-create).
export interface TenantGrantResponse {
  success: true
  grant: TenantGrant
}

// Source: tenant_manage.go:248 (tenant-grant-delete) — `deleted` is the grant id.
export interface TenantGrantDeleteResponse {
  success: true
  deleted: string
}

// Source: go/internal/handler/block_grant_manage.go:138 (block-grant-list) —
// owner-side only (filtered to the caller's own tenant; no global oracle, :124).
export interface BlockGrantListResponse {
  success: true
  grants: BlockGrant[]
}

// Source: block_grant_manage.go:120 (block-grant-create).
export interface BlockGrantResponse {
  success: true
  grant: BlockGrant
}

// Source: block_grant_manage.go:171 (block-grant-revoke) — echoes the revoked pair.
export interface BlockGrantRevokeResponse {
  success: true
  revoked: { block_id: string; grantee_tenant: string }
}

// Source: quota_manage.go:76/:136 — tenant-quota-get/set share this.
export interface TenantQuotaResponse {
  success: true
  quota: TenantQuotaView
}

// Source: go/internal/handler/blocks_audit.go:68 (writeBlocksAuditStatus) —
// blocks-audit-start/status share this. by_source is sensitivity_source → count
// (store.AuditProgress, sensitivity.go:166); scope is the tenant-LESS Scheduler
// home_scope snapshot (per-tenant audit is a later backend cut, §6.6).
export interface BlocksAuditStatusResponse {
  success: true
  scope: string
  pending: number
  by_source: Record<string, number>
  run: AuditStatus
}

// Source: go/internal/handler/blocks_classify.go:58 (writeBlocksClassifyStatus) —
// blocks-classify-start/status share this. NO `pending` (classify reports only
// by_source + run, unlike audit).
export interface BlocksClassifyStatusResponse {
  success: true
  scope: string
  by_source: Record<string, number>
  run: ClassifyStatus
}

// =============================================================================
// Tenant-Admin API-key manage types (design 05 §3, Wave TK1). ADDITIVE — owned
// by lib/api/keys.ts; the A1 section above (incl. TenantQuotaView /
// TenantQuotaResponse) is reused, never redeclared.
// =============================================================================

// Source: go/internal/store/api_keys.go:25 (ApiKey) — one row of context_api_keys
// as read back by api-key-list (store.ListApiKeys SELECT api_keys.go:118, scan
// :132). Metadata ONLY: the plaintext key is NEVER on this shape (it is returned
// once at creation, ApiKeyCreateResult). last_used_at is omitempty (null until
// first use → render as '—', never an epoch/Invalid-Date). tenant_role is the 059
// owner|admin|member column; it is NOT on the list SELECT yet (LÜCKE 1 / TK7a) —
// optional until that additive read-enrichment lands.
export interface ApiKeyView {
  id: string
  label: string
  home_scope: string
  allowed_scopes: string[]
  active: boolean
  last_used_at?: string
  created_at: string
  tenant_role?: string
}

// Source: go/internal/handler/context_manage.go:1346-1353 (handleApiKeyCreate
// happy path). The plaintext `api_key` is shown EXACTLY ONCE and is never re-
// derivable (only its SHA-256 hash is retained server-side) — the client must
// reveal-and-discard it, never persist it. tenant_role is the 059 owner|admin|
// member column: BE6 (design 03 §2/§7) adds it to the CreateApiKey RETURNING so
// the compound tenant-create owner-key carries role='owner'. OPTIONAL on the wire
// — absent on a pre-BE6 server and the reveal-once flows don't need it (design 05
// Offene #6); read-lenient bare string, like ApiKeyView.tenant_role. (Design 03
// §7 wrote it required; kept optional here so the pre-BE6 literal in
// keys.svelte.test.ts:44 still type-checks — a strict relaxation, not a drift.)
export interface ApiKeyCreateResult {
  success: true
  id: string
  label: string
  home_scope: string
  allowed_scopes: string[]
  api_key: string
  tenant_role?: string
}

// Source: go/internal/handler/context_manage.go:1370 (handleApiKeyList happy
// path). Tenant-filtered for a non-server-admin (resolveApiKeyListParams :1394-
// 1396) and active-only unless active_only=false is sent explicitly.
export interface ApiKeyListResponse {
  success: true
  keys: ApiKeyView[]
}

// =============================================================================
// Self-Service capabilities — frozen wire contract (FE-1 / FE-T1, design
// 05-frontend-a3-selfservice §1). ADDITIVE: only NEW interfaces live here. The
// in-place spec extensions ApiKeyCreateSpec.tenant_id (→ keys.ts, FE-T2) and
// TenantSpec.max_scopes/max_keys (→ tenants.ts, FE-T3) are deliberately NOT
// redeclared here — a duplicate would be a TS redeclare error (design 05 §1).
// Drift anchor = the Go structs + manage handlers cited per type.
// =============================================================================

// The 059 tenant_role CHECK domain (owner|admin|member), mirroring how
// TenantStatus names the 059 status domain. Used by the WRITE spec below, where
// the client MUST send a valid role; the READ shapes (ApiKeyView.tenant_role,
// WhoamiResponse.role, ApiKeyCreateResult.tenant_role) stay bare `string` for
// forward-compat (a future server role must not break the parse).
export type TenantRole = 'owner' | 'admin' | 'member'

// Source: design 03-be6-roles §5 (handleApiKeyUpdate). api-key-update mutates the
// 059 tenant_role and/or the active flag of ONE key, tenant-isolated. At least
// one of tenant_role/active must be set (server 400 otherwise). home_scope /
// allowed_scopes are deliberately NOT updatable from the FE (self-elevation risk,
// design 05 Offene #5). tierTenantAdmin; the per-resource delegation + last-owner
// guard is server-side (409/403).
export interface ApiKeyUpdateSpec {
  id: string
  tenant_role?: TenantRole
  active?: boolean
}

// Source: design 03-be6-roles §5 (handleApiKeyUpdate, 200 happy path) — the
// re-read key row after the update, carrying the new tenant_role + active.
export interface ApiKeyUpdateResult {
  success: true
  key: ApiKeyView
}

// Source: design 01-be5-scope-assign §3 (handleScopeCreate). The client sends
// ONLY the bare `name`; the server builds the full `<tenant_slug>:<name>` from
// ar.TenantID (S1 — server-authoritative prefixing, prefix injection is
// structurally impossible client-side). tenant_id is a server-admin-only override
// (A3c, provision for a foreign tenant); a non-server-admin's tenant_id is
// ignored/rejected server-side. tierTenantAdmin.
export interface ScopeCreateSpec {
  name: string
  tenant_id?: string
}

// Source: design 01-be5-scope-assign §3 (scope-create response, the handler
// owner) + design 05 §1. SLIM shape { success, scope, tenant_id } — `scope` is
// the FULL server-built name (e.g. "acme:research"). NOTE (unreconciled
// cross-doc): design 06 CD-7 ASSUMED a ScopeOverview-shaped nested
// `scope:{scope,block_count,key_count,tenant_id}`, but 06 itself defers to 01/02
// ("Falls Design 01/02 eine schlankere Shape friert … anpassen"). The handler
// doc (01) freezes the slim form → slim wins.
export interface ScopeCreateResult {
  success: true
  scope: string
  tenant_id: string
}

// Source: design 03-be6-roles §6 (handleTenantCreate compound JSON, the handler
// owner) + design 06 fixtures (§2.4 owner_key:'ctx_sk_…'). The compound
// tenant-create is atomic: tenant row + initial auto-prefixed scope + minted
// owner-key (role 'owner') — solving the K10 inert-tenant gap. owner_key is the
// reveal-once PLAINTEXT (shown exactly once, RevealOnceKey hygiene), NOT a nested
// object. UNRECONCILED cross-doc: design 05 §1 instead named the scope field
// `initial_scope` and typed owner_key as `ApiKeyCreateResult` (nested); the
// handler (03) + fixtures (06) concur on flat `scope` + flat `owner_key: string`,
// so that is encoded here. The master-synthesis must settle the field names
// before FE-A3a consumes the value (design 05 §4 wrote `result.owner_key.api_key`,
// which does NOT match this flat shape).
export interface TenantCreateResult {
  success: true
  tenant: Tenant
  scope: string
  owner_key_id: string
  owner_key: string
}

// Source: design 02-be5-tenant-quota §3 (tenant-limit-set / tenant-create
// seeding) — the structural Tenant-Limits patch. BOTH fields are mandatory in the
// spec (mirrors the server-side requirePresence on tenant-limit-set); null =
// unlimited for that dimension. Distinct axis from the per-scope cost/call
// TenantQuota (063): structure, not spend.
export interface TenantLimitSpec {
  max_scopes: number | null
  max_keys: number | null
}

// Source: design 05 §1 (tenant-usage-get) — tenant-admin-readable usage + limits
// for the /tenant self-service quota visibility (S3). null = unlimited. FLAG
// (design 05 Offene #3): this READ action is so far modeled ONLY in 05 — NOT yet
// in 02-be5-tenant-quota or 04-security-model. It must be frozen as
// tierTenantAdmin with the handler PINNING a non-server-admin onto ar.TenantID
// (req.ID read only when IsServerAdmin), else it is a cross-tenant counts leak.
export interface TenantUsageView {
  tenant_id: string
  max_scopes: number | null
  max_keys: number | null
  scope_count: number
  key_count: number
}
export interface TenantUsageResponse {
  success: true
  usage: TenantUsageView
}

// =============================================================================
// Block-type registry — frozen wire contract (workflow W1, K5). ADDITIVE. Drift
// anchor = go/internal/handler/types.go (typeView) + go/internal/store/
// blocktypes.go (BlockTypeRow), pinned by TestTypesGoldenShape; the config
// envelope vocabulary is design 01-§3.3 (the field truth per masterplan K5).
// A change to either side must update BOTH in lockstep (Go golden ↔ this file).
// =============================================================================

// The origin badge on the effective type (handler/types.go typeSourceForScope):
// 'builtin' = a row in the shipped '_global' namespace, 'tenant' = the caller's
// own tenant-scoped overlay. Derived from scope, not the `builtin` column.
export type TypeSource = 'builtin' | 'tenant'

// The config JSONB envelope (design 01-§3.3, "v":1). ALL fields optional on the
// wire: a stored config may be partial and the server fills the documented
// defaults at resolve time. The UI must render an unknown/missing field as its
// default, never crash — new config keys are forward-compatible.
export interface BlockTypeConfig {
  v: 1
  retrieval?: {
    policy?: 'full-pass' | 'excluded' | 'damped' | 'aggregate-to-parent'
    damping_factor?: number
    intent_patterns?: string[]
  }
  guard?: {
    check?: boolean
    candidate?: boolean
    threshold_duplicate?: number | null
    threshold_review?: number | null
  }
  dream?: { linkable?: boolean; link_classes?: string[] | null }
  digest?: { include?: boolean }
  overview?: { include?: boolean }
  parent?: { mode?: 'none' | 'optional' | 'required'; relationship?: string | null }
  classify?: {
    priority?: number
    metadata_flags?: string[]
    source_prefixes?: string[]
    title_patterns?: string[]
  }
  // Workflow status set (design 01-§3.3 cfgWorkflow, policy.go:281). Carried
  // VERBATIM in the config RawMessage (blocktypes.go:36), so it rides the wire
  // for every workflow-bearing type even though the earlier waves did not read
  // it. The board (U07) consumes `states` (the ordered column set / known-status
  // vocabulary) and `terminal` (the closed subset → collapsed columns) — the
  // board wire itself carries NO category, so this is the only policy source for
  // the open/closed/unmapped verdict (board-columns.ts).
  workflow?: {
    states?: string[]
    initial?: string
    terminal?: string[]
    forge_state_map?: Record<string, string>
  }
}

// Source: go/internal/handler/types.go (typeView) — one row of the effective
// type registry as read back by GET /api/types[/{name}]. config is carried
// verbatim (the API shows what the row stores); updated_by is omitempty (absent
// on a never-touched builtin seed row → optional on the wire).
export interface BlockTypeView {
  id: string
  name: string
  scope: string
  display_name: string
  description: string
  builtin: boolean
  is_default: boolean
  config: BlockTypeConfig
  created_at: string
  updated_at: string
  updated_by?: string
  source: TypeSource
}

// Source: go/internal/handler/types.go (HandleList) — effective list, '_global'
// ∪ the caller's own tenant namespace, tenant rows shadowing '_global' by name.
export interface TypesListResponse {
  success: true
  types: BlockTypeView[]
}

// Source: go/internal/handler/types.go (HandleGet) — one type; a foreign or
// unknown name is 404 {success:false,error} (raised as ApiError, no oracle).
export interface TypeResponse {
  success: true
  type: BlockTypeView
}

// Source: go/internal/handler/types_write.go (typeWritePayload) — the PUT
// /api/types/{name} body (workflow W2 write surface). `name` comes from the URL
// and `scope` is role-pinned server-side — NEITHER is a body field (the strict
// decoder 400s on an unknown/extra key, §5.2 scope-injection class). Every field
// is optional: an absent field keeps its value on update / takes the documented
// default on create, so a bare `{}` PUT never silently clears a field. `config`
// is the full BlockTypeConfig envelope (validated by DecodePolicy — a violation
// is a 422, surfaced as ApiError). is_default cannot change on an existing type
// (loud 422, not a silent no-op).
export interface BlockTypeWriteSpec {
  display_name?: string
  description?: string
  is_default?: boolean
  config?: BlockTypeConfig
}

// Source: types_write.go HandleDelete happy path — `deleted` is the removed
// type's name. A builtin (409 ErrBlockTypeBuiltin) or a still-referenced type
// (409 + active/archived count in the {success:false} envelope) is raised as
// ApiError, never this shape.
export interface TypeDeleteResponse {
  success: true
  deleted: string
}

// ============================================================================
// Workflow-UI wire types (design/04 §3.1 / U03). The fixtures in
// src/lib/api/__fixtures__/*.json are the shared contract source; the Go golden
// TestContractFreezeGolden (internal/handler/contract_freeze_golden_test.go)
// re-serializes the SAME files from the live handler structs, so a drift on
// either side turns red before deploy.
//
// K04-A is decided: the endpoint family is the /api/project/{id}/issues-style
// (built by W6/W7/W11), NOT the §3.1 POST /api/issues/list proposal. The shapes
// below follow the IST serialization.
// §3.1 → Ist DEVIATIONS (Ist wins): the list row is IssueRow (WorkflowBlockRow) —
// it has NO sync_state/external_ref/comment_count/labels/status field and NO
// top-level total/writable; the cursor is an OPAQUE base64 string, not the
// {after_updated,after_id} pair. Detail/comment bodies are the full block.
// ============================================================================

/** Server-set trust tag: issue/comment bodies are attacker-controlled markdown,
 * so every body-bearing response carries render:'untrusted' and the client must
 * route the body through the sanitising markdown pipeline. */
export type RenderMode = 'untrusted'

/** Opaque base64url keyset cursor — echoed straight back as ?after=. `null` =
 * end-of-data; on the FTS (q!=='') path it is ALWAYS null (rank order is not
 * keyset-paginable, context_search.go:110-114). Never parsed client-side. */
export type IssueCursor = string | null

// Source: go/internal/store/workflow.go (WorkflowBlockRow) — the minimal list +
// board row. Carries NO content (10k+ rows × N columns). type_name +
// workflow_status are the registry vocabulary the badges + board columns consume.
export interface IssueRow {
  id: string
  scope: string
  type_name: string
  title: string
  workflow_status: string
  updated_at: string
}

// Source: go/internal/store/blocks.go (Block, issueScanCols) — the full issue OR
// comment body (W6 detail/comment endpoints). content is the markdown SOURCE
// (HTML is client-only). Fields the issue SELECT leaves empty are omitempty on
// the wire (optional here); a comment has no workflow_status (absent), and `type`
// carries the registry key ('issue' | 'comment').
export interface IssueBlock {
  id: string
  category: string
  tags: string[]
  title: string
  content: string
  metadata: Record<string, unknown>
  scope: string
  content_hash?: string
  guard_status?: string
  sensitivity?: string
  sensitivity_source?: string
  type?: string
  lifecycle_state?: string
  type_source?: string
  workflow_status?: string
  created_at: string
  updated_at: string
}

// Source: project_issues.go writeIssueListPage — GET /api/project/{id}/issues.
export interface IssueListResponse {
  success: true
  render: RenderMode
  issues: IssueRow[]
  cursor: IssueCursor
}

// Source: project_issues.go HandleDetail — GET /api/project/{id}/issues/{block_id};
// full issue + the first inline page of the comment thread.
export interface IssueDetailResponse {
  success: true
  render: RenderMode
  issue: IssueBlock
  comments: IssueBlock[]
  comments_cursor: IssueCursor
}

// Source: project_issues.go HandleComments — GET …/issues/{block_id}/comments (ASC).
export interface IssueCommentsResponse {
  success: true
  render: RenderMode
  comments: IssueBlock[]
  cursor: IssueCursor
}

// Source: project_issues.go HandleBoard — GET /api/project/{id}/board. Each column
// has an index-only count + a first page + a resume cursor (fed back as
// ?status=<col>&after=…). The column SET is the type-config status set (never
// hardcoded); a data status absent from the config is unmapped and not shown.
export interface BoardColumn {
  status: string
  count: number
  issues: IssueRow[]
  cursor: IssueCursor
}
export interface BoardResponse {
  success: true
  render: RenderMode
  columns: BoardColumn[]
}

// Source: project_issues_write.go HandleCreate/HandlePatch — POST/PATCH issue.
export interface IssueMutateResponse {
  success: true
  render: RenderMode
  issue: IssueBlock
}
// Source: project_issues_write.go HandleCommentCreate — POST …/comments.
export interface CommentCreateResponse {
  success: true
  render: RenderMode
  comment: IssueBlock
}

// Source: go/internal/store/project.go (ProjectRow) — the /api/project register
// row (W4). token_secret is NEVER on the wire (json:"-"); forge/sync_cursor/
// metadata are opaque JSON envelopes; last_error/backoff_until/created_by are
// omitempty (optional here).
export interface ProjectRow {
  id: string
  tenant_id: string
  scope: string
  identity: string
  display_name: string
  forge: Record<string, unknown> | null
  webhook_secret_ref: string | null
  sync_status: string
  sync_enabled: boolean
  push_enabled: boolean
  last_sync_at: string | null
  last_error?: string
  backoff_until?: string
  sync_cursor: unknown
  created_at: string
  created_by?: string
  metadata: unknown
}
export interface ProjectListResponse {
  success: true
  projects: ProjectRow[]
}
export interface ProjectResponse {
  success: true
  project: ProjectRow
}

// Source: go/internal/forge/sync.go (SyncStatus) — the in-memory run state.
// started_at/finished_at are omitzero (absent while zero); run_id/last_error are
// omitempty.
export interface SyncRunStatus {
  project_id: string
  running: boolean
  dry_run: boolean
  started_at?: string
  finished_at?: string
  fetched: number
  prs_skipped: number
  pages: number
  applied: number
  pushed: number
  push_skipped: number
  pull_skipped: number
  pull_failed: number
  push_failed: number
  push_left: number
  push_refused: number
  push_waiting: number
  conflicts: number
  aborted: boolean
  backoff_set: boolean
  run_id?: string
  last_error?: string
}
// Source: go/internal/store/project_sync.go (SyncRunRow) — one DB history row.
export interface SyncRunRow {
  id: string
  project_id: string
  started_at: string
  finished_at: string | null
  status: string
  error?: string
  stats: unknown
}
// Source: project_sync.go HandleStatus — GET /api/project/{id}/sync (in-memory run
// merged with the DB history + the register's display columns).
export interface SyncStatusResponse {
  success: true
  project_id: string
  sync_status: string
  sync_enabled: boolean
  push_enabled: boolean
  token_set: boolean
  last_sync_at: string | null
  backoff_until: string | null
  last_error: string | null
  conflicts: number
  run: SyncRunStatus
  last_run: SyncRunRow | null
  recent_runs: SyncRunRow[]
}
// Source: project_sync.go HandleStart — POST /api/project/{id}/sync.
export interface SyncStartResponse {
  success: true
  run: SyncRunStatus
}

// =============================================================================
// Model API consumers — read wire contract (design/05 §3.2, wave W05-05).
// Drift anchor = the Go structs consumerView / keyView / peerView in
// internal/handler/model_consumers_read.go, whose JSON keys are pinned by
// TestConsumerViewGoldenKeys. No type here has a field for a key hash or a
// plaintext key — the secret is absent by structure, exactly like the Go side.
// The status strings are the SERVER's verdict at its own clock (B-11); the SPA
// renders them and never derives a status from expires_at.
// =============================================================================

/** Consumer status (store.ConsumerStatuses, design/05 §3.2). */
export type ConsumerStatus = 'active' | 'expiring' | 'rotating' | 'no_key' | 'inactive'

/** Model-key status in precedence order revoked ≻ expired ≻ superseded ≻ expiring ≻ active. */
export type ModelKeyStatus = 'revoked' | 'expired' | 'superseded' | 'expiring' | 'active'

/** One model key: its hint and lifecycle, never the secret (keyView). */
export interface KeyView {
  id: string
  /** key_hint, e.g. "ctxm_…a9Fq" — the only part of a key the read path carries. */
  hint: string
  status: ModelKeyStatus
  created_at: string
  expires_at: string | null
  revoked_at: string | null
  rotated_from: string | null
  /** Throttled to one write per minute per key server-side — render as ±1 min. */
  last_used_at: string | null
}

/** Binding of a ctx-peer consumer to the instance that proved itself — server-admin only (peerView). */
export interface PeerView {
  instance_id: string
  bound_at: string
}

/** One model consumer as the administration answers it (consumerView). */
export interface ConsumerView {
  id: string
  tenant_id: string
  tenant_slug: string
  label: string
  description: string
  /** app | ctx-peer — derived at create, immutable. Bare string for forward-compat. */
  kind: string
  /** null = only the _global catalog. */
  tenant_scope: string | null
  /** true = every offered model incl. future ones. */
  all_models: boolean
  /** The model aliases granted one by one (W01-9): sorted alias IDS, [] = none (never a name, never "*"). */
  models: string[]
  prompt_sensitivity: string
  fair_weight: number
  admission_lane: string
  /** null = any source address. */
  allowed_cidrs: string[] | null
  allow_plaintext: boolean
  /** Recording (migration 197): every request of the consumer is held in full in context_llm_recordings before it is served — set by a server-admin, readable in the database and by a server-admin on /gateway/recordings (#575). */
  record_bodies: boolean
  active: boolean
  status: ConsumerStatus
  /** max over the keys, 60 s precision. */
  last_used_at: string | null
  created_at: string
  /** Masked below server-admin unless the creator is a key of the reader's own tenant. */
  created_by_label: string | null
  /** list: the live keys (≤ 2); get: the chain. */
  keys: KeyView[]
  /** Length of the whole key chain. */
  keys_total: number
  /** null = no peer binding, or a reader below server-admin. */
  peer: PeerView | null
}

/** model-consumer-list answer: one keyset page; next_cursor is opaque, null on the last page. */
export interface ConsumerListResponse {
  success: true
  consumers: ConsumerView[]
  next_cursor: string | null
}

// --- Model API mutations + picker reads (wave W05-06, design/05 §4.2). Drift
// anchor = internal/handler/model_consumers.go (create/delete/update/revoke
// answers) and model_alias_manage.go modelAliasView + the list's `writable`.

/**
 * model-consumer-create answer: the consumer with its first key, and the key's
 * PLAINTEXT exactly once (`api_key`, ctxm_…). The caller reveals it through
 * RevealOnceKey and drops it — no store, no storage, no log ever holds it
 * (design/05 §5 B-6).
 */
export interface ConsumerCreateResult {
  success: true
  consumer: ConsumerView
  api_key: string
}

/** model-consumer-update answer (reactivation). */
export interface ConsumerUpdateResult {
  success: true
  consumer: ConsumerView
}

/**
 * model-consumer-delete / model-key-revoke answer. cancelled_inflight is the
 * number of running requests the server ended — null until it can end and
 * count them (W01-8), never a 0 that would claim none ran (V-01-e).
 */
export interface ConsumerRevokeResult {
  success: true
  cancelled_inflight: number | null
}

/** One model alias as model-alias-list answers it (modelAliasView + writable). */
export interface ModelAliasView {
  id: string
  /** '_global' or the tenant scope the alias belongs to. */
  scope: string
  /** The OpenAI model id external callers name. */
  name: string
  /** chat | embedding | rerank (immutable). Bare string for forward-compat. */
  kind: string
  role: string
  sensitivity: string
  policy: Record<string, unknown>
  description: string
  enabled: boolean
  created_at: string
  updated_at: string
  /** The caller may edit this row (server-admin: all; tenant-admin: its home scope). */
  writable: boolean
}

/** model-alias-list answer — a tenant-admin reads _global + its home scope, a server-admin every scope. */
export interface ModelAliasListResponse {
  success: true
  model_aliases: ModelAliasView[]
  count: number
}

// RC-D C5 — spa-forms (W05-07 policy edit, W05-08 rotation, W05-11 lane,
// W05-13 alias catalog; design/05 §3.3, §4.2, §4.5, §4.6). Drift anchors =
// internal/handler/model_consumers.go (update / rotate answers),
// model_alias_manage.go (alias writes) and — for the preview — the C7
// contract of model-alias-preview (W05-04, RC-D S1 report RCD-c7-cli-preview).
// Integrator (S3) merges this block next to the `// RC-D C6` block.

/**
 * Admission lane of a model consumer — CLOSED vocabulary (server CHECK
 * migrations/161_model_consumers.sql admission_lane IN ('urgent','bulk'),
 * handler LaneUrgent/LaneBulk; V-03-a). Never the dispatch class list
 * (DispatchBucket.class), which names queues, not lanes.
 */
export type ExternalLane = 'urgent' | 'bulk'

/**
 * model-consumer-update payload beyond the id (handler field set; kind,
 * tenant_id and expires_at do not exist — expiry changes need a rotation).
 * Only CHANGED fields are sent. Tier (server-authoritative, design/05 §4.5):
 * lowering prompt_sensitivity, raising the lane bulk → urgent, raising
 * fair_weight, allow_plaintext → true = server-admin only; widening models /
 * all_models / tenant_scope / the CIDR allowlist (incl. null = any source) =
 * granting (tenant-admin only with self-service, never on a ctx-peer).
 */
export interface ConsumerUpdateSpec {
  label?: string
  description?: string
  /** null = only the _global catalog (narrowing). */
  tenant_scope?: string | null
  all_models?: boolean
  /** Alias IDS; [] removes every grant. */
  models?: string[]
  prompt_sensitivity?: 'credentials' | 'personal' | 'internal' | 'public'
  admission_lane?: ExternalLane
  /** null = any source (widening when a list is stored). */
  allowed_cidrs?: string[] | null
}

/** model-key-rotate payload — grace in SECONDS (0 = revoke the predecessor now; ≤ 604 800). */
export interface ModelKeyRotateSpec {
  consumer_id: string
  grace: number
  /** Absolute expiry of the new key (RFC 3339); absent = now + key_max_lifetime. */
  expires_at?: string
}

/**
 * model-key-rotate answer: the NEW key's view and its PLAINTEXT exactly once
 * (`api_key`, ctxm_…) — revealed through RevealOnceKey and dropped (B-6), the
 * same discipline as ConsumerCreateResult.
 */
export interface ModelKeyRotateResult {
  success: true
  key: KeyView
  api_key: string
}

/** Alias kind vocabulary (migration 162 CHECK). Immutable after create (V-02-a). */
export type ModelAliasKind = 'chat' | 'embedding' | 'rerank'

/**
 * model-alias-create payload (data). `enabled` is REQUIRED on the wire — the
 * handler answers 422 without it and the SPA always sends it (K-05-2; a pool
 * suggestion is a draft: enabled:false). `scope` absent = the caller's home
 * scope (tenant-admin) / _global (server-admin); `tenant_id` server-admin only.
 * Lowering `sensitivity` below credentials needs confirm_sensitivity_downgrade
 * (server-admin; a tenant-admin gets 403).
 */
export interface ModelAliasCreateSpec {
  name: string
  kind: ModelAliasKind
  role: string
  enabled: boolean
  scope?: string
  tenant_id?: string
  sensitivity?: 'credentials' | 'personal' | 'internal' | 'public'
  policy?: Record<string, unknown>
  description?: string
  confirm_sensitivity_downgrade?: boolean
}

/**
 * model-alias-update payload (data; the alias id rides top-level). name, kind,
 * scope and tenant_id are IMMUTABLE (400 immutable_field) — the type has no
 * field for them. Only changed fields are sent; none ⇒ 400 "nothing to update".
 */
export interface ModelAliasUpdateSpec {
  role?: string
  sensitivity?: 'credentials' | 'personal' | 'internal' | 'public'
  policy?: Record<string, unknown>
  description?: string
  enabled?: boolean
  confirm_sensitivity_downgrade?: boolean
}

/** model-alias-create / -update answer. warnings e.g. "sensitivity lowered X → Y (confirmed)". */
export interface ModelAliasWriteResult {
  success: true
  model_alias: ModelAliasView
  warnings?: string[]
}

/**
 * model-alias-preview, chain mode (W05-04, server-admin; C7 owns the action —
 * contract RCD-c7-cli-preview-S1 §Vertrag): the alias by NAME as the consumer
 * resolves it (a tenant alias shadows the _global one), seen through ONE
 * consumer — consumer_id is required (the /v1 chain is a function of the
 * consumer: tenant gate, egress policy, lane, floor, tenant overlay).
 */
export interface AliasChainPreviewRequest {
  alias: string
  consumer_id: string
}

/** model-alias-preview, role mode — "Suggest from pool": the pool's primary model of a role. */
export interface AliasRolePreviewRequest {
  role: 'chat' | 'embed' | 'rerank'
}

/** One row of the previewed chain — the /v1 chain build without wire contact (oai.PreviewRow). */
export interface PreviewRow {
  backend: string
  /** local | lan | external (backends.Locality*) — `external` rows are marked in the UI. */
  locality: string
  provider_class: string
  billing: 'free' | 'metered' | 'unmetered'
  trust: string
  priority: number
}

/** A pool row the chain build dropped, at which stage, and why (oai.PreviewExclusion). */
export interface PreviewExclusion {
  backend: string
  stage: 'pool' | 'gateway_wire' | 'federation' | 'export' | 'tenant_quota' | 'egress' | 'external_offer'
  reason: string
}

/** The alias the preview resolved (oai.PreviewAlias); null = alias_not_resolved. */
export interface PreviewAlias {
  id: string
  name: string
  kind: string
  role: string
  scope: string
  sensitivity: string
}

/**
 * model-alias-preview chain answer (oai.ChainPreview). chain / excluded /
 * notes are never null; op and required_sensitivity are '' without an alias,
 * lane '' when the chain ends before the planner. notes e.g.
 * alias_not_resolved, alias_not_granted, no_eligible_backend,
 * tenant_quota_exhausted, lane_not_offered, chain_not_offered,
 * body_scan_may_raise, peer_hop_not_modeled, consumer_inactive, tenant_inactive,
 * tenant_scope_not_owned (the door refuses the consumer's keys; C7 S2).
 */
export interface ChainPreviewAnswer {
  success: true
  consumer_id: string
  alias: PreviewAlias | null
  op: '' | 'chat' | 'embed' | 'rerank'
  required_sensitivity: string
  /** The consumer's alias scope: its tenant_scope, '_global' for none and for a ctx-peer — never '' (preview.go scopeName). */
  scope: string
  lane: string
  chain: PreviewRow[]
  excluded: PreviewExclusion[]
  notes: string[]
}

/** model-alias-preview role answer: primary_model '' = the pool offers nothing for the role (fail-closed). */
export interface RoleSuggestionAnswer {
  success: true
  role: 'chat' | 'embed' | 'rerank'
  primary_model: string
}

// RC-D C6 =====================================================================
// Model API panels (RC-D cluster C6 = waves W05-09 consumer detail, W05-10
// usage panel, W05-12 limits panel, W05-17 status tile, W05-20 server-admin
// bridge; design/05 §4.6 + §7, design/06 §4.3/§4.8). This block is the SPA
// side of contracts whose Go side lands in other RC-D clusters — since S2 the
// shapes of THOSE clusters (Go wins, rc-d-s2-common.md §1):
//   - model-consumer-get: on root (W05-02, internal/handler/model_consumers_read.go).
//   - GET /api/llmlog?consumer_id=: C2 W06-17 (llmlogEntry + consumer_id).
//   - GET /api/usage and the /api/status sections gateway / usage_split_24h /
//     federation: C2 W06-16 (internal/llmusage/usage.go, handler/status_gateway.go).
//   - gateway-limits-get|set|delete: C1 W06-15 (handler/gateway_limits_manage.go).
//
// One rule for every number below: null is "not recorded" (or, in an
// effective limit, "unbounded") and is RENDERED as such — never coerced to 0
// (design/06 "null ≠ 0", the W05-10 gate).
// =============================================================================

/** The three gateway operations a limit, a usage series or a refusal belongs to (keyquota.Op). */
export type GatewayOp = 'chat' | 'embed' | 'rerank'

// --- W05-09: consumer detail (model-consumer-get, model_consumers_read.go) ---

/**
 * One row of a consumer's audit trail (consumerAuditRowJSON = the
 * GET /api/audit row + its entity type). The trail mixes the consumer's own
 * rows (policy changes), its keys' rows (create/rotate/revoke) and its limits
 * rows (gateway_limits); `entity_key` is the consumer id or the key id.
 * Values arrive redacted by the server (redactKeyState / redactActor) — the
 * SPA shows field NAMES, never the raw values of a key row (design/05 §3.2).
 */
export interface ConsumerAuditRow {
  entity_type: string
  id: string
  entity_key: string
  scope: string
  action: string
  old_value: unknown
  new_value: unknown
  api_key_id: string | null
  actor_label: string | null
  metadata: Record<string, unknown>
  created_at: string
}

/**
 * model-consumer-get answer (handleModelConsumerGet): the consumer with its
 * key CHAIN (newest first, ≤ gateway.consumer_chain_max; keys_truncated when
 * cut) and the newest audit rows of the consumer and its keys. An unknown,
 * foreign or key id answers 404 {success:false,"model consumer not found"}
 * byte-equal (No-Oracle, model_consumers.go:304-305) — raised as ApiError,
 * never this shape.
 */
export interface ConsumerGetResponse {
  success: true
  consumer: ConsumerView
  keys_truncated: boolean
  audit: ConsumerAuditRow[]
}

/**
 * One row of GET /api/llmlog?consumer_id= (C2 W06-17): the llmlog list entry
 * plus its consumer (null for knowledge-key and background rows). Metadata
 * only — the list is body-free by invariant. `error.detail` is the capped raw
 * text (llmlog.go errDetailCap); the panels never render it below
 * server-admin, only `error.class` (design/05 §4.3: a provider body can
 * carry prompt fragments). Below server-admin the detail route answers a
 * uniform 404 for every consumer row, so the SPA offers no detail link there.
 */
export interface ConsumerCallEntry extends LLMLogEntry {
  consumer_id: string | null
}

/** GET /api/llmlog?consumer_id= answer. */
export interface ConsumerCallsResponse {
  success: true
  entries: ConsumerCallEntry[]
}

// --- W05-10: usage panel (GET /api/usage, C2 W06-16 llmusage.Result) ---

/** The panel's windows (design/05 §4.6): 24h + 7d by the hour, 30d + 90d by the day — all within to − from ≤ 92 d. */
export type UsageWindow = '24h' | '7d' | '30d' | '90d'
export type UsageBucket = 'hour' | 'day'
export type UsageGroup = 'consumer' | 'alias' | 'pipeline' | 'source' | 'backend' | 'class' | 'instance'

/** The refusal-ledger reasons (keyquota/ledger.go RejectRate…RejectFederation; migration 167 CHECK). */
export type RejectReason = 'rate' | 'quota' | 'concurrency' | 'capacity' | 'model' | 'auth' | 'federation'

/**
 * One ledger reason of a bucket (llmusage.Refusal): n refusals, the mean wait
 * of those that waited (null when none waited); target and dispatch_class are
 * server-admin only and ABSENT (never "") otherwise. A reason may appear
 * several times with different details. For a consumer series the server
 * never sends `auth` (V-06-b: a 401 has no consumer) — and the SPA drops it
 * should it ever arrive.
 */
export interface UsageRefusal {
  reason: string
  detail?: string
  n: number
  wait_ms_avg: number | null
  target?: string
  dispatch_class?: string
}

/**
 * One bucket of one series (llmusage.Point). Every counter is nullable:
 * null = not recorded (the bucket lies before the rollup's coverage, or is
 * still running ⇒ complete:false), 0 = recorded, nothing happened.
 * Percentiles come from the latency histograms (null without — then the
 * response says hist:false and avg_ms carries the latency, marked as a mean).
 * `rejected` null = before the refusal ledger existed; [] = no refusals.
 */
export interface UsagePoint {
  bucket_start: string
  complete: boolean
  calls: number | null
  errors: number | null
  estimated_calls: number | null
  prompt_tokens: number | null
  completion_tokens: number | null
  gpu_ms: number | null
  avg_ms: number | null
  p50_ms: number | null
  p95_ms: number | null
  queue_p50_ms: number | null
  queue_p95_ms: number | null
  ttft_p50_ms: number | null
  ttft_p95_ms: number | null
  cost_usd: number | null
  rejected: UsageRefusal[] | null
}

/** One series: a group key (the consumer id for group=consumer) and its buckets in time order. */
export interface UsageSeries {
  key: string
  points: UsagePoint[]
}

/**
 * GET /api/usage?from&to&bucket&group&consumer answer (llmusage.Result).
 * `complete` = every point of every series is complete; `hist` = the
 * percentiles come from histograms (V-06-c) — false ⇒ the panel shows the
 * marked mean instead of an empty column. A foreign or unknown consumer
 * answers 200 with no series (no oracle).
 */
export interface UsageResponse {
  success: true
  from: string
  to: string
  bucket: UsageBucket
  group: UsageGroup
  complete: boolean
  hist: boolean
  series: UsageSeries[]
}

// --- W05-12: limits panel (gateway-limits-get|set|delete, C1 W06-15) ---

/** The subject a limits row belongs to (migration 168 ck_gl_subject_kind). The panel edits `consumer`. */
export type LimitSubjectKind = 'consumer' | 'tenant' | 'instance' | 'tenant_envelope'

/** The numeric limit dimensions of context_gateway_limits (migration 168), in display order. */
export type LimitDimension =
  | 'rpm'
  | 'tpm'
  | 'max_concurrency'
  | 'daily_tokens'
  | 'monthly_tokens'
  | 'daily_requests'
  | 'monthly_cost_usd'

/** The tier a limits row belongs to — derived from the CALLER server-side, never sent in a body. */
export type LimitTier = 'server' | 'tenant'

/**
 * One limits row's values (gatewaylimits.Values; JSON names = column names).
 * null = "this row says nothing" (inherits). Stored values are > 0 (CHECK) —
 * there is no 0 sentinel anywhere.
 */
export interface LimitValues {
  rpm: number | null
  tpm: number | null
  max_concurrency: number | null
  daily_tokens: number | null
  monthly_tokens: number | null
  daily_requests: number | null
  monthly_cost_usd: number | null
  allow_external: boolean | null
  allow_unmetered_external: boolean | null
}

/** A budget envelope's dimensions (GatewayLimitsBudget); null = unbounded. */
export interface LimitBudget {
  daily_tokens: number | null
  monthly_tokens: number | null
  daily_requests: number | null
  monthly_cost_usd: number | null
}

/**
 * The resolved limits of the subject (GatewayLimitsEffective): rates and
 * concurrency are never unbounded; a budget dimension null = unbounded (only
 * when its settings floor is 0). instance_envelope is server-admin only.
 */
export interface LimitEffective {
  rpm: number
  tpm: number
  max_concurrency: number
  daily_tokens: number | null
  monthly_tokens: number | null
  daily_requests: number | null
  monthly_cost_usd: number | null
  allow_external: boolean
  allow_unmetered_external: boolean
  tenant_envelope?: LimitBudget
  instance_envelope?: LimitBudget
}

/** The level that set an effective dimension (gatewaylimits.Source). */
export type LimitSource =
  | 'consumer_server'
  | 'consumer_tenant'
  | 'tenant_server'
  | 'tenant_tenant'
  | 'tenant_envelope'
  | 'instance'
  | 'settings'

/**
 * gateway-limits-get, one op (GatewayLimitsOp): the subject's stored server
 * and tenant rows (null = no row), the CEILING a tenant-tier write must stay
 * at or under (a null dimension = unbounded; never "unlimited" for a missing
 * server row — that is the setting's value), the effective values and the
 * source of each effective dimension.
 */
export interface LimitsOpView {
  server: LimitValues | null
  tenant: LimitValues | null
  /**
   * Present for consumer and tenant subjects (Snapshot.Ceiling), absent for
   * instance / tenant_envelope. Only the integer dimensions and the cost are
   * filled — allow_external / allow_unmetered_external are always null here.
   */
  ceiling?: LimitValues
  effective?: LimitEffective
  sources?: Partial<Record<keyof LimitValues, LimitSource>>
}

/** gateway-limits-get `limits` (GatewayLimitsView): one entry per op (all three without `op`). */
export interface GatewayLimitsView {
  subject_kind: LimitSubjectKind
  consumer_id?: string
  tenant_id?: string
  ops: Partial<Record<GatewayOp, LimitsOpView>>
}

/** gateway-limits-get answer. A foreign or unknown consumer answers the No-Oracle 404 (ApiError). */
export interface GatewayLimitsGetResponse {
  success: true
  limits: GatewayLimitsView
}

/**
 * gateway-limits-set answer: the stored row (a write is a FULL replacement of
 * the caller-tier row of one op; the body is flat — subject + op + every
 * dimension, null = unset — and carries NO tier). The panel re-reads the view
 * per gateway-limits-get afterwards. A tenant-admin value over the ceiling
 * answers 400 {error:"limit widens: <field> — <why>", param:<field>} (writeGLFieldError); an invalid value
 * 400 {error:"invalid data: …", param}.
 */
export interface GatewayLimitsSetResponse {
  success: true
  /** GatewayLimitsRow: the ids are omitempty — consumer_id for a consumer row, tenant_id for a tenant / envelope row. */
  limits: LimitValues & { subject_kind: LimitSubjectKind; consumer_id?: string; tenant_id?: string; op: GatewayOp; tier: LimitTier }
}

/** gateway-limits-delete answer: whether the caller-tier row of the op existed. */
export interface GatewayLimitsDeleteResponse {
  success: true
  deleted: boolean
}

// --- W05-17: status tile "Model API" (/api/status, C2 W06-16) ---

/** One consumer of the 1-h top list (in-memory ring, V-06-d). */
export interface GatewayTopConsumer {
  consumer_id: string
  requests: number
  tokens: number
}

/** One op of the instance envelope: used and limit tokens of the UTC day (server-admin only). */
export interface GatewayEnvelopeUse {
  used: number
  limit: number
}

/**
 * /api/status `gateway` (handler/status_gateway.go gatewayStatus). PRESENT
 * on both paths while gateway.enabled is on and a feed is wired; ABSENT
 * otherwise — the tile is then off. The tenant-admin path carries only the
 * tenant's own consumers' figures and never instance_envelope, auth or
 * events. The internal/external partition per target is not repeated here:
 * the server-admin tile reads it from `dispatch.targets` (A03-W3), the
 * tenant tile reads the coarse depth class from `dispatch_tenant.targets`
 * (never a number, V-03-b).
 */
/** One recording consumer's requests in this process: admitted = in_flight + recorded + unrecordable. */
export interface GatewayRecordingConsumer {
  consumer_id: string
  admitted: number
  in_flight: number
  recorded: number
  unrecordable: number
  unfinished: number
  stream_answers_unrecorded: number
}

/** gateway.recording of GET /api/status (server-admin). */
export interface GatewayRecording {
  process_id: string
  since: string
  held_bytes: number
  /** Rows and outcomes that wait now, for memory of the recording or for a statement slot (issue #574). */
  waiting_statements: number
  consumers: GatewayRecordingConsumer[]
}

export interface GatewayStatus {
  enabled: boolean
  consumers: number
  /**
   * null until the meter feeds it (C2: null ≠ 0) — rendered "not recorded".
   * S3: stampGateway does not assign it yet, so today it is always null.
   */
  reservations_open: number | null
  /** null until the in-memory ledger feeds it (C2) — "not recorded"; {} = no refusals. Always null today (S3). */
  rejections_5m: Record<string, number> | null
  /** stampGateway always sends an array ([] without traffic); null is tolerated as an empty list. */
  top_consumers_1h: GatewayTopConsumer[] | null
  consumers_used_1h: number
  consumers_expiring: number
  /** Ids of the active consumers with record_bodies on, sorted (the tenant's own on the tenant path); [] when none. */
  recording_consumers: string[]
  /** Server-admin only: this process's count of the recording consumers' requests (docs/operations.md "Recording a consumer"). */
  recording?: GatewayRecording
  /** Server-admin only; not assigned by stampGateway yet (S3) — absent today. */
  instance_envelope?: Record<string, GatewayEnvelopeUse>
  /**
   * Server-admin only. handler.ModelAuthStats carries NO json tags: the keys
   * are the Go field names (Accepted, Invalid, …, SemaphoreWaitTotal in ns).
   */
  auth?: Record<string, number>
  /** Server-admin only. usageevents.Stats, untagged as well: Noted, Deduped, Written, Dropped, Failed, PeerBound. */
  events?: Record<string, number>
  /** The generation's timestamp — present on both paths whenever `gateway` is. */
  generated_at?: string
}

/** /api/status `usage_split_24h`, one target × source × class (llmusage.SplitRow). Server-admin only. */
export interface UsageSplit24hRow {
  target: string
  source: string
  class: string
  calls: number
  gpu_ms: number
}

/** /api/status `federation` — the federation counters (server-admin only). */
export interface FederationStatus {
  // the ledger-fed counters are null until their source exists (C2 *int64)
  loop_rejects: number | null
  depth_rejects: number | null
  header_invalid: number | null
  header_ignored: number
  peer_without_path: number
  peer_mismatch: number | null
  embed_space_rejects: number | null
  busy: number | null
  stamp_without_identity: number
  peer_bound: number
}

// Declaration merge into StatusResponse (kept inside this block; the S3
// integrator may fold it into the interface above). Absent = a server before
// RC-D, the gateway switched off or no feed — the Model API tile stays off.
export interface StatusResponse {
  gateway?: GatewayStatus | null
  usage_split_24h?: UsageSplit24hRow[] | null
  federation?: FederationStatus | null
}
// RC-D C6 end ==================================================================

// FOLGE-Z ======================================================================
// No silent values when a model consumer is created (Z4) and vision without an
// extra step (Z5) — the SPA side of the C-GO contract in
// briefings/FOLGE-Z-INDEX.md §3 (C-GO extends field names, never renames).
// Until the S3 integration the Go side is mocked in e2e/fixtures.ts and
// e2e/gateway-panels-fixtures.ts exactly by §3. Every field the server adds
// here is OPTIONAL on the read side: a server before FOLGE-Z omits it, and the
// SPA then says "not reported" — it never invents a number or a capability.
// The three interface merges below follow the RC-D C6 precedent
// (StatusResponse); the S3 integrator may fold them into their interfaces.
// =============================================================================

/**
 * One op's start limits in the model-consumer-create request (§3 `L`): the
 * dimensions of gateway-limits-set, each > 0 or omitted (no 0 sentinel, no
 * null). The row lands at the CALLER's tier (server-admin ⇒ consumer_server,
 * tenant-admin ⇒ consumer_tenant, which can only narrow) — the tier is never
 * sent.
 */
export interface ConsumerStartLimits {
  rpm?: number
  tpm?: number
  max_concurrency?: number
  daily_tokens?: number
  monthly_tokens?: number
  daily_requests?: number
  monthly_cost_usd?: number
  allow_external?: boolean
  allow_unmetered_external?: boolean
}

/** model-consumer-create `limits` (§3): only the ops the caller sets. */
export type ConsumerCreateLimits = Partial<Record<GatewayOp, ConsumerStartLimits>>

/** The level that set an effective dimension of a consumer (§3 `E.sources`). */
export type EffectiveLimitSource =
  | 'settings'
  | 'instance'
  | 'tenant_server'
  | 'tenant_tenant'
  | 'consumer_server'
  | 'consumer_tenant'
  | 'default'

/**
 * One op's effective limits in the model-consumer-create / -get answer (§3
 * `E`): rates and concurrency are numbers, a budget dimension null = unbounded,
 * `sources` names the level per dimension.
 */
export interface EffectiveOpLimits {
  rpm: number
  tpm: number
  max_concurrency: number
  daily_tokens: number | null
  monthly_tokens: number | null
  daily_requests: number | null
  monthly_cost_usd: number | null
  allow_external: boolean
  allow_unmetered_external: boolean
  sources: Partial<Record<keyof LimitValues, EffectiveLimitSource>>
}

/** §3 `effective_limits`: one entry per op. */
export type EffectiveLimits = Record<GatewayOp, EffectiveOpLimits>

/**
 * Merge: the create answer carries the effective limits (absent = a server
 * before FOLGE-Z; null = the server could not resolve them, e.g. the limits
 * registry is not wired) — both read "not reported".
 */
export interface ConsumerCreateResult {
  effective_limits?: EffectiveLimits | null
}

/** Where an alias's effective vision comes from (§3): its policy, the backend probe, or nothing image-capable. */
export type VisionSource = 'policy' | 'backend' | 'none'

/** Merge: model-alias-list / -get rows (§3; absent = a server before FOLGE-Z). */
export interface ModelAliasView {
  effective_vision?: boolean
  vision_source?: VisionSource
}

/** One backend row's probed capabilities (§3; vision null = unknown, probed_at null = never probed; reason only on unknown). */
export interface BackendCapabilities {
  vision: boolean | null
  probed_at: string | null
  source: string
  reason?: string
}

/** One pool row behind a dispatch target with its probe result (status_capabilities.go, FOLGE-Z Z1). */
export interface DispatchTargetCapability {
  backend: string
  capabilities: BackendCapabilities
}

/** Merge: dispatch.targets[] carries the probe results of its rows (absent = a server before FOLGE-Z). */
export interface DispatchTarget {
  capabilities?: DispatchTargetCapability[]
}

/** Merge: backend-list rows (§3; absent = a server before FOLGE-Z). */
export interface BackendView {
  capabilities?: BackendCapabilities
}
// FOLGE-Z end ==================================================================

// #575 recordings ==============================================================
// The server-admin's view of context_llm_recordings: five POST /api/manage
// actions model-recording-* (go/internal/handler/model_recordings.go,
// model_recordings_translate.go; blocks: go/internal/recblocks). docs/api.md
// "Recordings of a recording consumer".

/** This process's counts of one recording consumer (oai.RecordingConsumer, GET /api/status gateway.recording). */
export interface RecordingProcessCounts {
  admitted: number
  in_flight: number
  recorded: number
  unrecordable: number
  unfinished: number
  stream_answers_unrecorded: number
}

/** One consumer of model-recording-consumers (llmlog.RecordingConsumer + process). */
export interface RecordingConsumerView {
  consumer_id: string
  /** null: the consumer row is gone (its recordings stay — no foreign key). */
  label: string | null
  tenant_id: string | null
  tenant_slug: string | null
  record_bodies: boolean
  active: boolean
  deleted: boolean
  last_recorded_at: string | null
  /** null when this ctxd process admitted none of its requests. */
  process: RecordingProcessCounts | null
}

/** model-recording-consumers. */
export interface RecordingConsumersResponse {
  success: true
  process_id: string
  /** When this process's counts began. */
  since: string
  consumers: RecordingConsumerView[]
}

/** The op filter of model-recording-list (none = no route parsed the request). */
export type RecordingOpFilter = 'chat' | 'embed' | 'rerank' | 'none'
/** The state filter. */
export type RecordingStateFilter = 'open' | 'done'
/** The status-class filter (none = the gateway wrote no status). */
export type RecordingStatusFilter = '2xx' | '3xx' | '4xx' | '5xx' | 'none'

/** One recording without its bodies (llmlog.RecordingMeta). */
export interface RecordingMeta {
  id: string
  consumer_id: string
  created_at: string
  finished_at: string | null
  process_id: string
  model_key_id: string | null
  path: string
  op: string | null
  client_request_id: string | null
  model: string | null
  stream: boolean | null
  declared_bytes: number | null
  request_bytes: number
  request_complete: boolean
  /** open | done */
  state: string
  status: number | null
  code: string | null
  response_bytes: number
  /** The retention NULLed the request body. */
  request_cleared: boolean
  /** No response body: cleared by the retention when response_bytes > 0, never recorded otherwise. */
  response_null: boolean
}

/** model-recording-list. */
export interface RecordingListResponse {
  success: true
  recordings: RecordingMeta[]
  /** Opaque; null at the end of the consumer's line. */
  next_cursor: string | null
  /** Rows this call walked. */
  scanned: number
  /** A filtered walk stopped at its bound (2000 rows); next_cursor goes on from there. */
  scan_limit_reached: boolean
}

/** One side of a recording (recblocks.Side). */
export interface RecordingSide {
  address: 'request' | 'response'
  /** request: present | cleared | empty; response: present | cleared | none | pending */
  state: string
  /** json | not_json | not_utf8 — only when present. */
  format?: string
  bytes: number
  stream_lines?: number
  stream_lines_unparsed?: number
}

/** One block of a recording (recblocks.Block + its preview, recordingBlockView). */
export interface RecordingBlock {
  address: string
  side: 'request' | 'response'
  /** text | image | audio | file | tool_call | tool_result | json | tokens | error | raw */
  kind: string
  role?: string
  name?: string
  tool_call_id?: string
  media_type?: string
  bytes: number
  utf8: boolean
  translatable: boolean
  /** false: a payload (image, audio, file) — read in windows only. */
  inline: boolean
  preview: string
  preview_truncated: boolean
  /** No preview inline: a payload, not valid UTF-8, or past the answer's preview budget. */
  preview_omitted: boolean
  /** role, name, tool_call_id or media_type was cut to 256 bytes (the raw body holds it whole). */
  labels_truncated?: boolean
}

/** model-recording-get. */
export interface RecordingGetResponse {
  success: true
  recording: RecordingMeta
  request: RecordingSide
  response: RecordingSide
  /** One page of the blocks (at most 500), from block_offset on. */
  blocks: RecordingBlock[]
  /** The index of the page's first block among all blocks of the recording. */
  block_offset: number
  /** The number of all blocks of the recording (request blocks first, then the answer's). */
  blocks_total: number
}

/** model-recording-read — one window; data is base64. */
export interface RecordingReadResponse {
  success: true
  address: string
  offset: number
  limit: number
  total: number
  eof: boolean
  /** Only for a block (not for the whole-body addresses request/response). */
  utf8?: boolean
  data: string
}

/** model-recording-translate — one chunk, generated by a model, stored nowhere. */
export interface RecordingTranslateResponse {
  success: true
  id: string
  address: string
  chunk: number
  chunks: number
  language: string
  /** Markdown. */
  text: string
  model: string
  generated: true
}
// #575 recordings end ==========================================================
