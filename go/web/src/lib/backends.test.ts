// Pool-editor pure-logic gates: trust ranks + elevation (the confirm trigger),
// the priority sort, model_map row<->object conversion, the create spec and the
// update diff (raw-key-presence semantics: only changed keys, an emptied list
// clears), the referenced_by split (settings keys vs "backend:" pool rows) and
// the dangling scan (refs whose secret is gone).

import { describe, expect, it } from 'vitest'
import { ApiError } from './api'
import type { BackendListItem, BackendTestResult, BackendView, SecretMeta, SettingView } from './api/types'
import {
  asksPlaintextConfirm,
  backendDiff,
  createSpec,
  draftFromBackend,
  fieldErrors,
  isEmptySpec,
  isTrustElevation,
  modelMapToRows,
  PROVIDER_CLASSES,
  rowsToModelMap,
  secretUsage,
  sortBackends,
  splitSecretRefs,
  testFindings,
  trustRank,
} from './backends'

function bv(p: Partial<BackendView> & Pick<BackendView, 'name'>): BackendView {
  return {
    id: p.id ?? `id-${p.name}`,
    base_url: 'http://x',
    protocol: 'openai',
    provider_class: 'generic',
    scope: '_global',
    api_key_ref: '',
    trust: 'public',
    locality: 'local',
    roles: [],
    model_map: {},
    timeouts: {},
    num_ctx: 0,
    priority: 0,
    enabled: true,
    extra_headers: {},
    extra_body: {},
    limits: {},
    metadata: {},
    ...p,
  }
}

function item(p: Partial<BackendListItem> & Pick<BackendListItem, 'name'>): BackendListItem {
  return { ...bv(p), effective_state: 'active', cooldown_remaining_s: 0, consecutive_fails: 0, ...p }
}

function setting(p: Partial<SettingView> & Pick<SettingView, 'key'>): SettingView {
  return { type: 'string', mutability: 'hot', value: '', source: 'env', default: '', ...p }
}

// Wire enum of provider_class, pinned against backends/validate.go
// validateIdentity: ctx is writable since F-W5 (migration 166).
describe('PROVIDER_CLASSES', () => {
  it('matches the validate.go enum, ctx included', () => {
    expect([...PROVIDER_CLASSES]).toEqual(['generic', 'llamacpp', 'openrouter', 'ctx'])
  })
})

describe('trust', () => {
  it('ranks the four FIX levels, unknown admits nothing', () => {
    expect(trustRank('full-trust')).toBe(3)
    expect(trustRank('no-credentials')).toBe(2)
    expect(trustRank('non-personal')).toBe(1)
    expect(trustRank('public')).toBe(0)
    expect(trustRank('bogus')).toBe(-1)
  })

  it('detects elevation only when the rank rises', () => {
    expect(isTrustElevation('public', 'full-trust')).toBe(true)
    expect(isTrustElevation('non-personal', 'no-credentials')).toBe(true)
    expect(isTrustElevation('full-trust', 'public')).toBe(false)
    expect(isTrustElevation('no-credentials', 'no-credentials')).toBe(false)
  })
})

describe('sortBackends', () => {
  it('orders priority DESC then name ASC (the server Chain order)', () => {
    const list = [
      item({ name: 'b', priority: 5 }),
      item({ name: 'a', priority: 10 }),
      item({ name: 'c', priority: 5 }),
    ]
    expect(sortBackends(list).map((b) => b.name)).toEqual(['a', 'b', 'c'])
  })

  it('does not mutate the input', () => {
    const list = [item({ name: 'b', priority: 1 }), item({ name: 'a', priority: 2 })]
    sortBackends(list)
    expect(list.map((b) => b.name)).toEqual(['b', 'a'])
  })
})

describe('model_map conversion', () => {
  it('round-trips object form and preserves params', () => {
    const mm = { chat: { model: 'qwen', params: { temp: 0.7 } }, default: { model: 'fallback' } }
    const rows = modelMapToRows(mm)
    expect(rows).toContainEqual({ role: 'chat', model: 'qwen', params: { temp: 0.7 } })
    const back = rowsToModelMap(rows)
    expect(back.chat).toEqual({ model: 'qwen', params: { temp: 0.7 } })
    expect(back.default).toEqual({ model: 'fallback' })
  })

  it('drops blank rows and trims', () => {
    const out = rowsToModelMap([
      { role: ' chat ', model: ' m ' },
      { role: '', model: 'x' },
      { role: 'dream', model: '' },
    ])
    expect(out).toEqual({ chat: { model: 'm' } })
  })
})

describe('createSpec', () => {
  it('includes name + core fields, drops auto-locality and empty api_key_ref', () => {
    const draft = draftFromBackend(bv({ name: 'x', trust: 'public', locality: '', api_key_ref: '' }))
    const spec = createSpec('herbert-chat', draft)
    expect(spec.name).toBe('herbert-chat')
    expect(spec.locality).toBeUndefined()
    expect(spec.api_key_ref).toBeUndefined()
    expect(spec.trust).toBe('public')
  })

  it('keeps an explicit locality and api_key_ref', () => {
    const draft = draftFromBackend(bv({ name: 'x', locality: 'external', api_key_ref: 'or.key' }))
    const spec = createSpec('or', draft)
    expect(spec.locality).toBe('external')
    expect(spec.api_key_ref).toBe('or.key')
  })

  it('carries an in-dialog metadata patch, omits it when absent', () => {
    const draft = draftFromBackend(bv({ name: 'x' }))
    expect(createSpec('x', draft).metadata).toBeUndefined()
    draft.metadata = { embed_equivalence_verified: true }
    expect(createSpec('x', draft).metadata).toEqual({ embed_equivalence_verified: true })
  })
})

describe('backendDiff', () => {
  it('emits only the changed scalar fields', () => {
    const orig = bv({ name: 'x', base_url: 'http://a', num_ctx: 4096, trust: 'public' })
    const draft = draftFromBackend(orig)
    draft.base_url = 'http://b'
    draft.trust = 'no-credentials'
    const spec = backendDiff(orig, draft)
    expect(spec).toEqual({ base_url: 'http://b', trust: 'no-credentials' })
  })

  it('treats roles as an order-insensitive set', () => {
    const orig = bv({ name: 'x', roles: ['chat', 'synthesis'] })
    const draft = draftFromBackend(orig)
    draft.roles = ['synthesis', 'chat']
    expect(isEmptySpec(backendDiff(orig, draft))).toBe(true)
    draft.roles = ['synthesis', 'chat', 'dream']
    expect(backendDiff(orig, draft).roles).toEqual(['synthesis', 'chat', 'dream'])
  })

  it('a withheld api_key_ref (row the caller cannot write) drafts as empty and diffs to nothing', () => {
    const orig = bv({ name: 'x', api_key_ref: undefined })
    const draft = draftFromBackend(orig)
    expect(draft.api_key_ref).toBe('')
    expect(isEmptySpec(backendDiff(orig, draft))).toBe(true)
    expect(secretUsage([], [item({ name: 'x', api_key_ref: undefined })], []).dangling).toEqual([])
  })

  it('sends an explicit empty roles to CLEAR a previously set list', () => {
    const orig = bv({ name: 'x', roles: ['chat'] })
    const draft = draftFromBackend(orig)
    draft.roles = []
    expect(backendDiff(orig, draft).roles).toEqual([])
  })

  it('detects model_map changes incl. params', () => {
    const orig = bv({ name: 'x', model_map: { chat: { model: 'a' } } })
    const draft = draftFromBackend(orig)
    expect(isEmptySpec(backendDiff(orig, draft))).toBe(true)
    draft.model_map = { chat: { model: 'b' } }
    expect(backendDiff(orig, draft).model_map).toEqual({ chat: { model: 'b' } })
  })

  it('MERGES a metadata patch over the stored object (applySpec replaces wholesale)', () => {
    const orig = bv({ name: 'x', metadata: { score_domain: 'logit', other: 1 } })
    const draft = draftFromBackend(orig)
    expect(backendDiff(orig, draft).metadata).toBeUndefined()
    draft.metadata = { embed_equivalence_verified: true }
    expect(backendDiff(orig, draft).metadata).toEqual({
      score_domain: 'logit',
      other: 1,
      embed_equivalence_verified: true,
    })
  })
})

describe('fieldErrors', () => {
  it('extracts the 422 fields array off ApiError.details', () => {
    const err = new ApiError(422, 'validation', 'validation failed', null, {
      success: false,
      error: 'validation failed',
      fields: [{ field: 'model_map', message: 'role "chat" has no model_map entry and no default' }],
    })
    expect(fieldErrors(err)).toEqual([
      { field: 'model_map', message: 'role "chat" has no model_map entry and no default' },
    ])
  })

  it('returns empty for a failure without fields', () => {
    expect(fieldErrors(new ApiError(400, 'bad_request', 'nope'))).toEqual([])
    expect(fieldErrors(new Error('network'))).toEqual([])
  })
})

describe('splitSecretRefs', () => {
  it('splits the flat referenced_by by its "backend:" prefix', () => {
    // Vehicle swap (β10): the six *.api_key keys left the registry, so
    // server.db_password is the only live settings key that can appear in a
    // referenced_by list at all. The function is key-agnostic — it splits on
    // the prefix, not on the registry — and the second settings entry stays
    // because multiplicity and order are part of what it must preserve.
    expect(splitSecretRefs(['server.db_password', 'backend:openrouter', 'dream.language'])).toEqual({
      settings: ['server.db_password', 'dream.language'],
      backends: ['openrouter'],
    })
  })

  it('treats a settings key that merely CONTAINS "backend" as a settings key', () => {
    // Only the prefix marks a pool row; a key like backend.pool.enabled is a
    // settings key and must not land in the backends bucket.
    expect(splitSecretRefs(['backend.pool.enabled', 'backends:weird'])).toEqual({
      settings: ['backend.pool.enabled', 'backends:weird'],
      backends: [],
    })
  })

  it('strips only the first prefix — a row named like a prefix stays intact', () => {
    expect(splitSecretRefs(['backend:backend:odd']).backends).toEqual(['backend:odd'])
  })

  it('drops a bare prefix instead of rendering an anonymous reference', () => {
    expect(splitSecretRefs(['backend:'])).toEqual({ settings: [], backends: [] })
  })

  it('handles the empty and the absent list', () => {
    expect(splitSecretRefs([])).toEqual({ settings: [], backends: [] })
    expect(splitSecretRefs(undefined)).toEqual({ settings: [], backends: [] })
  })
})

describe('secretUsage', () => {
  const secrets: SecretMeta[] = [
    { name: 'or.key', key_version: 1, created_at: 't', referenced_by: ['server.db_password'] },
  ]

  // An INTACT backend ref is not the client's business any more: the server
  // reports it in referenced_by as "backend:router" (splitSecretRefs below).
  // Re-deriving it here showed the same reference twice under two labels.
  it('stays silent about a backend ref whose secret exists', () => {
    const backends = [item({ name: 'router', api_key_ref: 'or.key' })]
    const u = secretUsage(secrets, backends, [])
    expect(u.dangling).toEqual([])
  })

  it('flags a backend referencing a missing secret', () => {
    const backends = [item({ name: 'router', api_key_ref: 'gone' })]
    const u = secretUsage(secrets, backends, [])
    expect(u.dangling).toContainEqual({ source: 'backend', ref: 'router', secret: 'gone' })
  })

  it('flags a db-sourced sensitive setting pointing at a missing secret', () => {
    const settings = [setting({ key: 'server.db_password', sensitive: true, source: 'db', value: 'gone' })]
    const u = secretUsage(secrets, [], settings)
    expect(u.dangling).toContainEqual({ source: 'setting', ref: 'server.db_password', secret: 'gone' })
  })

  it('ignores env-sourced and non-sensitive settings (no secret name there)', () => {
    const settings = [
      setting({ key: 'server.db_password', sensitive: true, source: 'env', value: 'set' }),
      setting({ key: 'dream.language', sensitive: false, source: 'db', value: 'something' }),
    ]
    const u = secretUsage(secrets, [], settings)
    expect(u.dangling).toEqual([])
  })
})

// The refusal of handler/backends_plaintext.go (plaintextModelKeyRefusal): the
// dialog opens the confirm on it and on nothing else.
describe('asksPlaintextConfirm', () => {
  const refusal =
    'base_url is plain http:// and the secret named by api_key_ref holds a ctx model key (ctxm_) — every call would ' +
    'carry the key unencrypted; requires confirm_plaintext_credential:true (or an https:// base_url)'

  it('knows the refusal by the field it names', () => {
    expect(asksPlaintextConfirm(new ApiError(400, 'bad_request', refusal))).toBe(true)
  })

  it('leaves every other failure alone', () => {
    expect(asksPlaintextConfirm(new ApiError(400, 'bad_request', 'requires confirm_trust_elevation:true'))).toBe(false)
    expect(asksPlaintextConfirm(new ApiError(502, 'internal', refusal))).toBe(false)
    expect(asksPlaintextConfirm(new Error('network'))).toBe(false)
  })
})

describe('testFindings', () => {
  function result(p: Partial<BackendTestResult>): BackendTestResult {
    return { success: true, reachable: true, latency_ms: 5, checks: { base_url: 'ok' }, ...p }
  }
  const texts = (t: BackendTestResult, cls = 'generic'): string[] => testFindings(t, cls).map((f) => f.text)
  const bad = (t: BackendTestResult, cls = 'generic'): string[] =>
    testFindings(t, cls)
      .filter((f) => f.bad)
      .map((f) => f.text)

  it('shows the checks alone where no model was probed', () => {
    const t = result({ checks: { base_url: 'error: status 404', auth: 'ok' }, models: null })
    expect(testFindings(t, 'generic')).toEqual([
      { text: 'base_url: error: status 404', bad: true },
      { text: 'auth: ok', bad: false },
    ])
  })

  it('names each model once, with its kind, and the window', () => {
    const t = result({
      checks: { base_url: 'ok', model_qwen3: 'ok' },
      models: [
        { model: 'qwen3', kind: 'chat', roles: ['synthesis'], check: 'ok' },
        { model: 'harrier', kind: 'embed', roles: ['embed'], check: 'error: timeout' },
      ],
      window: { declared: 16384, tokens: 24576, fallback: 0 },
    })
    expect(texts(t)).toEqual([
      'base_url: ok',
      'chat qwen3: ok',
      'embed harrier: error: timeout',
      'window: 16384, its server runs 24576',
    ])
    expect(bad(t)).toEqual(['embed harrier: error: timeout'])
  })

  it('names a model the server does not serve, with what it serves', () => {
    const t = result({
      checks: { base_url: 'ok', model_qwen5: 'error: bad_request' },
      models: [
        {
          model: 'qwen5',
          replaces: ['qwen3'],
          kind: 'chat',
          roles: ['synthesis'],
          check: 'error: bad_request',
          served: false,
          served_models: ['harrier', 'qwen4'],
        },
      ],
    })
    expect(bad(t)).toEqual(['chat qwen5 (extra_body, not qwen3): not served — it serves harrier, qwen4'])
  })

  it('calls a failed request of a listed model by its class', () => {
    const t = result({ models: [{ model: 'm', kind: 'chat', roles: [], check: 'error: auth', served: true }] })
    expect(bad(t)).toEqual(['chat m: error: auth'])
  })

  it('marks a chat row without a window, unless something resolves one', () => {
    const none = { declared: 0, tokens: 0, reason: 'no_field', fallback: 0 }
    expect(bad(result({ window: none }))).toEqual([
      'window: none declared — every question ends in "synthesis failed"',
    ])
    expect(bad(result({ window: { ...none, tokens: 4096 } }))[0]).toContain('its server runs 4096')
    expect(texts(result({ window: none }), 'openrouter')).toContain('window: per request')
    expect(bad(result({ window: none }), 'openrouter')).toEqual([])
    // A server that says what an openrouter row gets per request is believed.
    expect(texts(result({ window: { ...none, auto: { tokens: 253952 } } }), 'openrouter')).toContain(
      'window: per request, 253952 at its best provider',
    )
    const off = { ...none, auto: { tokens: 0, reason: 'off' } }
    expect(bad(result({ window: off }), 'openrouter')[0]).toContain('pool.openrouter_window_ttl is 0')
    const dark = { ...none, auto: { tokens: 0, reason: 'no_provider_window' } }
    expect(bad(result({ window: dark }), 'openrouter')[0]).toContain('no provider window found')
    expect(texts(result({ window: { ...off, fallback: 8192 } }), 'openrouter')).toContain('window: 8192 (pool fallback)')
    expect(texts(result({ window: { ...none, fallback: 8192 } }))).toContain('window: 8192 (pool fallback)')
    expect(bad(result({ window: { ...none, fallback: 8192 } }))).toEqual([])
  })
})
