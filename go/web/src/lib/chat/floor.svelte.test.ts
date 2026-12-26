// The chat store's floor check and live usage (issue #750, the owner's
// decision of 2026-12-21): the detail's floor_check is kept for the status
// line, a send with a warning shown goes out (no dialog, no block) and marks
// that warning as sent past, and the usage events of a turn are collected.

import { beforeEach, describe, expect, it, vi } from 'vitest'

vi.mock('./stream', () => ({ streamTurn: vi.fn() }))
vi.mock('./api', () => ({
  listSessions: vi.fn().mockResolvedValue({ success: true, sessions: [] }),
  getSession: vi.fn(),
  deleteSession: vi.fn(),
}))

import { ApiError } from '../api'
import { getSession } from './api'
import { floorKey, statusLine } from './status'
import { streamTurn } from './stream'
import { ChatStore } from './store.svelte'
import type { FloorCheck } from './types'

const streamMock = vi.mocked(streamTurn)
const getMock = vi.mocked(getSession)
const below: FloorCheck = { state: 'below', results: 1, floor: 'internal', route: 'public', scopes: ['tfr:a'] }

function detail(floor: FloorCheck) {
  return { success: true as const, session: { id: 's1', title: 't', scope: 'tfr:a', max_sensitivity: 'public' as const, created_at: '', updated_at: '' }, messages: [], floor_check: floor }
}

describe('ChatStore floor check (#750)', () => {
  beforeEach(() => {
    streamMock.mockReset()
    getMock.mockReset()
  })

  it('keeps the floor check of an opened session and clears it for a new chat', async () => {
    getMock.mockResolvedValueOnce(detail(below))
    const s = new ChatStore(() => 'k')
    await s.selectSession('s1')
    expect(s.floor).toEqual(below)
    expect(s.floorSent).toBeNull()
    s.newSession()
    expect(s.floor).toBeNull()
  })

  it('sends past a shown warning and marks it as sent past once the server took the turn', async () => {
    const ok: FloorCheck = { state: 'ok', route: 'internal' }
    getMock.mockResolvedValueOnce(detail(below)).mockResolvedValueOnce(detail(ok))
    streamMock.mockImplementationOnce(async (req, _csrf, on) => {
      expect(req.session_id).toBe('s1') // the turn goes out, on the same session
      expect(s.floorSent).toBeNull() // not before the server took it
      on('session', { session_id: 's1', user_seq: 5 })
      expect(s.floorSent).toBe(floorKey('s1', below))
      on('usage', { iteration: 1, prompt_tokens: 1200, completion_tokens: 30, draft_accept: 0, duration_ms: 900 })
      expect(s.liveUsage).toHaveLength(1)
      on('done', { finish_reason: 'stop', assistant_seq: 6, iterations: 1, total_ms: 950 })
    })
    const s = new ChatStore(() => 'k')
    await s.selectSession('s1')
    await s.send('go on')
    expect(streamMock).toHaveBeenCalledTimes(1)
    expect(s.floor).toEqual(ok) // the reload after the turn reads the check again
    expect(s.liveUsage).toEqual([]) // the stored answer carries the numbers now
  })

  it('does not mark a warning as sent past when the turn never started', async () => {
    getMock.mockResolvedValue(detail(below))
    streamMock.mockRejectedValueOnce(new ApiError(409, 'conflict', 'a turn is already running for this session', null, null))
    const s = new ChatStore(() => 'k')
    await s.selectSession('s1')
    await s.send('go on')
    expect(s.floorSent).toBeNull()
  })

  it('marks nothing when the check is ok', async () => {
    getMock.mockResolvedValue(detail({ state: 'ok', route: 'public' }))
    streamMock.mockResolvedValueOnce(undefined)
    const s = new ChatStore(() => 'k')
    await s.selectSession('s1')
    await s.send('go on')
    expect(s.floorSent).toBeNull()
  })
})

describe('ChatStore live turn after its stream (#750)', () => {
  const backend = (name: string, window: number) => ({ backend: name, model: 'm', trust: 'full-trust', tools_active: true, fallback: false, window })
  const usage = (iteration: number, prompt: number) => ({ iteration, prompt_tokens: prompt, completion_tokens: 30, draft_accept: 0, duration_ms: 1000 })

  beforeEach(() => {
    streamMock.mockReset()
    getMock.mockReset()
  })

  it("counts a call against the window of the backend that answered it, not the next call's", () => {
    const s = new ChatStore(() => 'k')
    s.applyEvent('backend', backend('small', 8192))
    s.applyEvent('usage', usage(1, 1200))
    s.applyEvent('backend', backend('large', 32768)) // the next call has begun
    expect(statusLine(s).usage).toBe('Context 1200 / 8192 tok · answer 30 tok · 30.0 tok/s')
    s.applyEvent('usage', usage(2, 1500))
    expect(statusLine(s).usage).toBe('Context 1500 / 32768 tok · answer 60 tok · 30.0 tok/s')
  })

  it('keeps the answer and its numbers when the stored turn cannot be read', async () => {
    getMock.mockRejectedValueOnce(new ApiError(502, 'internal', 'bad gateway', null, null))
    streamMock.mockImplementationOnce(async (_req, _csrf, on) => {
      on('session', { session_id: 's1', user_seq: 1 })
      on('backend', backend('small', 8192))
      on('delta', { text: 'The answer.' })
      on('usage', usage(1, 1200))
      on('done', { finish_reason: 'stop', assistant_seq: 2, iterations: 1, total_ms: 1000 })
    })
    const s = new ChatStore(() => 'k')
    await s.send('q')
    expect(s.streaming).toBe(false)
    expect(s.liveAssistant).toBe('The answer.')
    expect(statusLine(s).usage).toBe('Context 1200 / 8192 tok · answer 30 tok · 30.0 tok/s')

    // Opened again while it still cannot be read, it stays, with its question.
    getMock.mockRejectedValueOnce(new ApiError(502, 'internal', 'bad gateway', null, null))
    await s.selectSession('s1')
    expect(s.messages.map((m) => m.content)).toEqual(['q'])
    expect(s.liveAssistant).toBe('The answer.')
    expect(s.liveUsage).toHaveLength(1)

    // The next read of the session replaces it.
    getMock.mockResolvedValueOnce(detail({ state: 'ok', route: 'public' }))
    await s.selectSession('s1')
    expect(s.liveAssistant).toBe('')
    expect(s.liveUsage).toEqual([])
  })

  it('keeps the open session when a turn was sent while another one loaded', async () => {
    getMock.mockResolvedValueOnce(detail(below))
    const s = new ChatStore(() => 'k')
    await s.selectSession('s1')
    let loaded: (d: ReturnType<typeof detail>) => void = () => {}
    getMock.mockReturnValueOnce(new Promise((resolve) => (loaded = resolve)))
    const opening = s.selectSession('s2')
    streamMock.mockImplementationOnce(async (_req, _csrf, on) => {
      on('delta', { text: 'Half an ans' })
      loaded(detail({ state: 'ok', route: 'public' }))
      await opening
      on('error', { code: 'internal', retryable: true })
    })
    await s.send('q')
    expect(s.currentId).toBe('s1') // the partial below is of this session
    expect(s.messages.map((m) => m.content)).toEqual(['q'])
    expect(s.liveAssistant).toBe('Half an ans')
    expect(s.loadingSession).toBe(false)
  })

  it('starts a new chat without the turn that stayed in view', () => {
    const s = new ChatStore(() => 'k')
    s.applyEvent('delta', { text: 'The answer.' })
    s.newSession()
    expect(s.liveAssistant).toBe('')
  })

  it('drops the live part of a saturated turn that is given up, with its question', () => {
    const s = new ChatStore(() => 'k')
    s.applyEvent('tool_call', { iteration: 1, id: 'c1', name: 'ctx_query', arguments: {} })
    s.applyEvent('error', { code: 'saturated', retryable: true })
    expect(s.liveTools).toHaveLength(1)
    s.cancelSaturation()
    expect(s.liveTools).toEqual([])
  })
})
