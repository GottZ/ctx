// backends.ts binding gates: what a row's test asks (probe "models" by
// default, as `ctx backends test`; the reachability test without a probe) and
// where the confirm of a plaintext ctx model key travels — in `data` of the
// write and of the probe on an unsaved spec, only when it was given. Pure node.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { configureApi } from '../api'
import { createBackend, testBackend, testEmbedEquivalence, updateBackend } from './backends'

function stubFetch(): ReturnType<typeof vi.fn> {
  const mock = vi.fn(() =>
    Promise.resolve(
      new Response(JSON.stringify({ success: true }), { status: 200, headers: { 'Content-Type': 'application/json' } }),
    ),
  )
  vi.stubGlobal('fetch', mock)
  return mock
}

function sent(mock: ReturnType<typeof vi.fn>): Record<string, unknown> {
  const init = mock.mock.calls.at(-1)?.[1] as RequestInit
  return JSON.parse(String(init.body)) as Record<string, unknown>
}

beforeEach(() => configureApi({ getCsrfToken: () => null, onUnauthorized: () => {} }))
afterEach(() => vi.unstubAllGlobals())

describe('testBackend', () => {
  it('asks the models of the row by default', async () => {
    const mock = stubFetch()
    await testBackend('id-1')
    expect(sent(mock)).toEqual({ action: 'backend-test', id: 'id-1', data: { probe: 'models' } })
  })

  it('asks the base URL alone on request', async () => {
    const mock = stubFetch()
    await testBackend('id-1', 'reachability')
    expect(sent(mock)).toEqual({ action: 'backend-test', id: 'id-1' })
  })
})

describe('confirm_plaintext_credential', () => {
  const spec = { base_url: 'http://peer:8080', api_key_ref: 'peer-key' }

  it('travels with the write it confirms', async () => {
    const mock = stubFetch()
    await createBackend(spec, { confirmPlaintextCredential: true })
    expect(sent(mock)).toEqual({ action: 'backend-create', data: { ...spec, confirm_plaintext_credential: true } })
    await updateBackend('id-1', spec, { confirmPlaintextCredential: true })
    expect(sent(mock)).toEqual({
      action: 'backend-update',
      id: 'id-1',
      data: { ...spec, confirm_plaintext_credential: true },
    })
  })

  it('travels with the probe that sends the key before the row exists', async () => {
    const mock = stubFetch()
    await testEmbedEquivalence(spec, undefined, { confirmPlaintextCredential: true })
    expect(sent(mock)).toEqual({
      action: 'backend-test',
      data: { ...spec, confirm_plaintext_credential: true, probe: 'embed-equivalence' },
    })
  })

  it('is absent when nobody gave it', async () => {
    const mock = stubFetch()
    await createBackend(spec, { confirmTrustElevation: true, confirmPlaintextCredential: false })
    expect(sent(mock)).toEqual({ action: 'backend-create', data: { ...spec, confirm_trust_elevation: true } })
    await testEmbedEquivalence(spec, 'id-1')
    expect(sent(mock)).toEqual({ action: 'backend-test', id: 'id-1', data: { ...spec, probe: 'embed-equivalence' } })
  })
})
