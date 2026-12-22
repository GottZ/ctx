// Pure helpers for the pool editor (design 04-§3.5). Trust ranks + elevation
// detection mirror backends/trust.go for UX only — the server stays
// authoritative (it answers 400 without confirm_trust_elevation). The enum
// option lists, model_map row<->object conversion, the update diff (so a patch
// touches only changed keys, honoring the server's raw-key-presence semantics)
// and the client-side secret-usage join all live here so vitest covers them
// without a DOM.

import { toApiError } from './api'
import type {
  BackendListItem,
  BackendSpec,
  BackendTestResult,
  BackendView,
  BackendWindowReport,
  ModelSpec,
  SecretMeta,
  SettingView,
} from './api/types'

export interface BackendFieldError {
  field: string
  message: string
}

/** Per-field validation errors carried on a 422 (ValidateBackend → fields[]);
 *  empty for any other failure. Lets the dialog show errors next to fields. */
export function fieldErrors(err: unknown): BackendFieldError[] {
  const f = toApiError(err).details?.fields
  if (!Array.isArray(f)) return []
  return f.filter(
    (x): x is BackendFieldError =>
      typeof x === 'object' && x !== null && typeof (x as { field?: unknown }).field === 'string',
  )
}

/** True for the 400 a write or a probe answers when a ctx model key would
 *  travel to a plain http:// base_url without confirm_plaintext_credential
 *  (B24). The dialog holds only the secret's name, so the server says it; its
 *  text names the field. */
export function asksPlaintextConfirm(err: unknown): boolean {
  const e = toApiError(err)
  return e.status === 400 && e.message.includes('confirm_plaintext_credential')
}

/** One line of a test verdict. */
export interface TestFinding {
  text: string
  bad: boolean
}

/**
 * The findings of a backend test, in the order they are read: the probe's
 * checks, then per model what the server answered to a real request, then the
 * chat model's window. A model's request is in `checks` too (the older answer
 * shape, `model_<name>`) and is not listed twice.
 */
export function testFindings(t: BackendTestResult, providerClass: string): TestFinding[] {
  const models = t.models ?? []
  const named = new Set(models.map((m) => `model_${m.model}`))
  const out: TestFinding[] = Object.entries(t.checks)
    .filter(([k]) => !named.has(k))
    .map(([k, v]) => ({ text: `${k}: ${v}`, bad: v.startsWith('error') }))
  for (const m of models) {
    let text = `${m.kind} ${m.model}`
    if (m.replaces?.length) text += ` (extra_body, not ${m.replaces.join(', ')})`
    text += `: ${m.served === false ? 'not served' : m.check}`
    if (m.served === false && m.served_models?.length) text += ` — it serves ${m.served_models.join(', ')}`
    out.push({ text, bad: m.check !== 'ok' })
  }
  if (t.window) out.push(windowFinding(t.window, providerClass))
  return out
}

// A chat row without a window answers no question (promptguard, E10); an
// openrouter row takes its best provider's per request where one is named
// (auto; a server before it leaves the field out), and the pool's fallback
// plans every row without one.
function windowFinding(w: BackendWindowReport, providerClass: string): TestFinding {
  const reported = w.tokens > 0 ? `, its server runs ${w.tokens}` : ''
  if (w.declared > 0) return { text: `window: ${w.declared}${reported}`, bad: false }
  if (w.auto ? w.auto.tokens > 0 : providerClass === 'openrouter')
    return { text: `window: per request${w.auto ? `, ${w.auto.tokens} at its best provider` : ''}`, bad: false }
  if (w.fallback > 0) return { text: `window: ${w.fallback} (pool fallback)${reported}`, bad: false }
  const none = { off: ', pool.openrouter_window_ttl is 0', no_provider_window: ', no provider window found' }[w.auto?.reason ?? ''] ?? ''
  return { text: `window: none declared${none}${reported} — every question ends in "synthesis failed"`, bad: true }
}

// Trust levels, most→least trusted, with the user's semantics (design §3.5).
// rank mirrors backends/trust.go; an elevation (rank rose) needs confirmation.
export interface TrustLevel {
  value: string
  rank: number
  tip: string
}
export const TRUST_LEVELS: TrustLevel[] = [
  { value: 'full-trust', rank: 3, tip: 'lokale Modelle + Cloud ohne Datenspeicherung — darf Credentials sehen' },
  { value: 'no-credentials', rank: 2, tip: 'keine Passwörter/Credentials verlassen diesen Backend' },
  { value: 'non-personal', rank: 1, tip: 'keine persönlichen Daten — nur internes Material' },
  {
    value: 'public',
    rank: 0,
    tip: 'darf auch öffentliche Cloud sehen (z. B. DeepSeek/China) — nur public Content wie Prompt-Benchmarks',
  },
]

/** Display order = the server's Chain order (pool.go): priority DESC, name ASC.
 *  Returns a new array; the input is untouched. */
export function sortBackends(backends: BackendListItem[]): BackendListItem[] {
  return [...backends].sort((a, b) => b.priority - a.priority || a.name.localeCompare(b.name))
}

const TRUST_RANK = new Map(TRUST_LEVELS.map((t) => [t.value, t.rank]))

/** Rank of a trust level; -1 for unknown (admits nothing) — mirrors trust.go. */
export function trustRank(trust: string): number {
  return TRUST_RANK.get(trust) ?? -1
}

/** True when next is more trusted than prev — the server demands confirm then. */
export function isTrustElevation(prev: string, next: string): boolean {
  return trustRank(next) > trustRank(prev)
}

// Wire enums (verified against backends/validate.go, NOT the design doc which
// undercounted locality). locality is also auto-derived from base_url on create
// and cross-checked against the host, so '' (auto) is the sane default.
export const PROTOCOLS = ['openai', 'ollama', 'anthropic', 'rerank'] as const
export const PROVIDER_CLASSES = ['generic', 'llamacpp', 'openrouter', 'ctx'] as const
export const LOCALITIES = ['local', 'lan', 'external'] as const

// Core roles (backend.go); free-text proxy roles are allowed but warn server-side.
export const CORE_ROLES = [
  'synthesis',
  'translate',
  'embed',
  'rerank',
  'dream',
  'digest',
  'chat',
  'dream-embed',
  'classify',
] as const

// model_map row form for the line editor. params (rare) are preserved verbatim
// across edits but not surfaced as editable fields.
export interface ModelMapRow {
  role: string
  model: string
  params?: Record<string, unknown>
}

export function modelMapToRows(mm: Record<string, ModelSpec>): ModelMapRow[] {
  return Object.entries(mm).map(([role, spec]) => ({ role, model: spec.model, params: spec.params }))
}

/** Rows → wire object form {role:{model,params?}}, dropping blank rows. */
export function rowsToModelMap(rows: ModelMapRow[]): Record<string, ModelSpec> {
  const out: Record<string, ModelSpec> = {}
  for (const r of rows) {
    const role = r.role.trim()
    const model = r.model.trim()
    if (role === '' || model === '') continue
    out[role] = r.params ? { model, params: r.params } : { model }
  }
  return out
}

function sameSet(a: string[], b: string[]): boolean {
  if (a.length !== b.length) return false
  const sa = [...a].sort()
  const sb = [...b].sort()
  return sa.every((v, i) => v === sb[i])
}

function sameModelMap(a: Record<string, ModelSpec>, b: Record<string, ModelSpec>): boolean {
  const ak = Object.keys(a)
  if (ak.length !== Object.keys(b).length) return false
  return ak.every(
    (k) =>
      b[k] !== undefined &&
      a[k].model === b[k].model &&
      JSON.stringify(a[k].params ?? null) === JSON.stringify(b[k].params ?? null),
  )
}

/** The editable surface of the backend dialog (name immutable; priority/enabled
 *  are table-level single-field patches, not part of this draft). */
export interface BackendDraft {
  base_url: string
  protocol: string
  provider_class: string
  api_key_ref: string
  locality: string // '' = auto-derive (omitted on create)
  num_ctx: number
  trust: string
  roles: string[]
  model_map: Record<string, ModelSpec>
  // disable-profile membership (092, U01-W6): the profile names this backend
  // belongs to. The dialog checkbox section edits it; it rides on the same
  // create/update patch (raw-key presence — see createSpec/backendDiff).
  disable_profiles: string[]
  // metadata additions earned in-dialog (today: the embed-equivalence
  // metadata_patch). Absent = untouched; the dialog never edits metadata
  // directly, it only merges server-produced patches in.
  metadata?: Record<string, unknown>
}

export function draftFromBackend(b: BackendView): BackendDraft {
  return {
    base_url: b.base_url,
    protocol: b.protocol,
    provider_class: b.provider_class,
    api_key_ref: b.api_key_ref ?? '',
    locality: b.locality,
    num_ctx: b.num_ctx,
    trust: b.trust,
    roles: [...b.roles],
    model_map: { ...b.model_map },
    disable_profiles: [...(b.disable_profiles ?? [])],
  }
}

/** A create spec: name + every meaningful draft field. locality '' is dropped
 *  so the server auto-derives it from base_url. */
export function createSpec(name: string, d: BackendDraft): BackendSpec {
  const spec: BackendSpec = {
    name,
    base_url: d.base_url,
    protocol: d.protocol,
    provider_class: d.provider_class,
    trust: d.trust,
    num_ctx: d.num_ctx,
    roles: d.roles,
    model_map: d.model_map,
  }
  if (d.api_key_ref) spec.api_key_ref = d.api_key_ref
  if (d.locality) spec.locality = d.locality
  // Membership is always sent on create so the join is set from the start; []
  // is the harmless no-op (clears nothing on a fresh backend).
  spec.disable_profiles = d.disable_profiles
  if (d.metadata) spec.metadata = d.metadata
  return spec
}

/** An update patch carrying ONLY changed fields — relies on the server keeping
 *  omitted keys (raw-key presence). An explicit roles:[]/model_map:{} clears. */
export function backendDiff(original: BackendView, d: BackendDraft): BackendSpec {
  const spec: BackendSpec = {}
  if (d.base_url !== original.base_url) spec.base_url = d.base_url
  if (d.protocol !== original.protocol) spec.protocol = d.protocol
  if (d.provider_class !== original.provider_class) spec.provider_class = d.provider_class
  if (d.api_key_ref !== (original.api_key_ref ?? '')) spec.api_key_ref = d.api_key_ref
  if (d.locality !== original.locality) spec.locality = d.locality
  if (d.num_ctx !== original.num_ctx) spec.num_ctx = d.num_ctx
  if (d.trust !== original.trust) spec.trust = d.trust
  if (!sameSet(d.roles, original.roles)) spec.roles = d.roles
  if (!sameModelMap(d.model_map, original.model_map)) spec.model_map = d.model_map
  // Only patch membership when it changed — an absent key leaves the join
  // untouched server-side (§4.3); an explicit [] clears all memberships.
  if (!sameSet(d.disable_profiles, original.disable_profiles ?? [])) spec.disable_profiles = d.disable_profiles
  // metadata REPLACES server-side (applySpec) — merge over the stored object
  // so an in-dialog patch never drops score_domain & friends.
  if (d.metadata) spec.metadata = { ...original.metadata, ...d.metadata }
  return spec
}

/** True when an update patch has no field changes (skip the round-trip). */
export function isEmptySpec(spec: BackendSpec): boolean {
  return Object.keys(spec).length === 0
}

// ---- referenced_by split (server truth, 04-W5) ------------------------------

/** Marks a referenced_by entry as a backend pool row (handler/sealbox.go
 *  backendRefPrefix). Everything else is a settings key, verbatim. */
export const BACKEND_REF_PREFIX = 'backend:'

/** One secret's references, split by TYPE — the shape the UI renders and the
 *  delete-confirm text keys off. Both kinds block a DELETE with 409. */
export interface SecretRefs {
  /** config keys whose secret_ref override names the secret */
  settings: string[]
  /** context_backends row names whose api_key_ref names it */
  backends: string[]
}

/**
 * Splits GET /api/secrets `referenced_by` into its two reference types. The
 * server sends ONE flat array; the "backend:" prefix is what tells the two
 * apart, and this is the only place that knows it.
 *
 * Deliberately the single source of truth for what references a secret: the
 * server scans context_settings AND context_backends across every scope it may
 * see, which is strictly more than the FE's loaded lists. A bare "backend:"
 * (empty row name) cannot occur — the server only emits rows with a name — and
 * is dropped rather than rendered as an anonymous reference.
 */
export function splitSecretRefs(referencedBy: readonly string[] | undefined): SecretRefs {
  const refs: SecretRefs = { settings: [], backends: [] }
  for (const entry of referencedBy ?? []) {
    if (entry.startsWith(BACKEND_REF_PREFIX)) {
      const name = entry.slice(BACKEND_REF_PREFIX.length)
      if (name !== '') refs.backends.push(name)
      continue
    }
    refs.settings.push(entry)
  }
  return refs
}

// ---- secret usage join (design §3.5: derived "fehlt" status) ----------------

export interface SecretUsage {
  /** refs pointing at a non-existent secret — the derived "fehlt" status. */
  dangling: { source: 'backend' | 'setting'; ref: string; secret: string }[]
}

/**
 * Scans the loaded lists for refs whose secret does not exist ("fehlt").
 *
 * Only the DANGLING direction — the intact direction (which refs a secret has)
 * is server truth via splitSecretRefs, and re-deriving it here produced the
 * same reference twice under two labels. The server also scans rows the FE
 * never loads, so a client join could only ever be a subset of it.
 *
 * The dangling direction is the half the server cannot report: referenced_by
 * hangs off EXISTING secret rows, so a ref naming a secret that is gone
 * appears in no secret's list at all.
 */
export function secretUsage(
  secrets: SecretMeta[],
  backends: BackendListItem[],
  settings: SettingView[],
): SecretUsage {
  const known = new Set(secrets.map((s) => s.name))
  const dangling: SecretUsage['dangling'] = []

  for (const b of backends) {
    const ref = b.api_key_ref
    if (!ref) continue
    if (!known.has(ref)) dangling.push({ source: 'backend', ref: b.name, secret: ref })
  }

  // sensitive db-sourced settings carry the secret_ref name as their value
  // (handler/settings.go masking rule); env-sourced render "(set via env)".
  for (const s of settings) {
    if (!s.sensitive || s.source !== 'db' || typeof s.value !== 'string') continue
    if (!known.has(s.value)) dangling.push({ source: 'setting', ref: s.key, secret: s.value })
  }

  return { dangling }
}
