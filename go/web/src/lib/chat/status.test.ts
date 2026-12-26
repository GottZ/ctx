// The composer's status line (issue #750): what it reads from a stored
// history, a live turn and a floor check.

import { describe, expect, it } from 'vitest'
import { cardLevel, conversationLevel, floorKey, floorText, lastTurn, statusLine, usageText } from './status'
import { ChatStore } from './store.svelte'
import type { ChatMessage, FloorCheck, StagedWriteInfo } from './types'

const at = '2026-12-21T20:00:00Z'
const user = (seq: number): ChatMessage => ({ seq, role: 'user', content: 'q', sensitivity: 'public', created_at: at })
const answer = (seq: number, p: number, c: number, ms: number, window?: number): ChatMessage => ({
  seq,
  role: 'assistant',
  content: 'a',
  sensitivity: 'public',
  prompt_tokens: p,
  completion_tokens: c,
  duration_ms: ms,
  metadata: window ? { window } : undefined,
  created_at: at,
})

describe('the level of a staged write', () => {
  it('a conversation is at its highest stored message; the one being sent does not count', () => {
    const level = (messages: ChatMessage[], liveLevel = 'public'): string => conversationLevel({ messages, liveLevel })
    expect(level([])).toBe('public')
    expect(level([user(1), { ...answer(2, 1, 1, 1), sensitivity: 'credentials' }, { ...user(3), sensitivity: 'internal' }])).toBe('credentials')
    expect(level([user(1), { ...user(-1), sensitivity: 'personal' }])).toBe('public')
    expect(level([user(1)], 'personal')).toBe('personal')
  })

  it('the turn in view raises it with its message and with each result, until the stored one is read', () => {
    const s = new ChatStore(() => null)
    const result = { iteration: 1, id: 'c1', name: 'ctx_get', ok: true, duration_ms: 1, chars: 1, truncated: false, summary: '', blocks: [] }
    s.applyEvent('session', { session_id: 's1', user_seq: 1, max_sensitivity: 'internal' })
    expect(conversationLevel(s)).toBe('internal')
    s.applyEvent('tool_result', { ...result, max_sensitivity: 'credentials' })
    expect(conversationLevel(s)).toBe('credentials')
    s.applyEvent('tool_result', result) // a server that does not name it
    expect(conversationLevel(s)).toBe('credentials')
    s.newSession()
    expect(conversationLevel(s)).toBe('public')
  })

  const card = (sensitivity: string, sensitivity_without?: string): StagedWriteInfo => ({
    payload_hash: 'h', op: 'store', scope: 's', category: 'c', title: 't', content_preview: '', content_chars: 0, expires_at: null,
    sensitivity, sensitivity_without,
  })
  it.each([
    // the card, the conversation now, the level it is stored at, the one without the conversation
    ['its own level', card('internal'), 'public', 'internal', ''],
    ['raised at the stage', card('credentials', 'internal'), 'credentials', 'credentials', 'internal'],
    ['raised since the stage', card('internal'), 'credentials', 'credentials', 'internal'],
    ['raised at the stage and since', card('personal', 'internal'), 'credentials', 'credentials', 'internal'],
    ['an update card of an older release', card(''), 'credentials', '', ''],
  ])('%s', (_name, staged, conversation, level, without) => {
    expect(cardLevel(staged, conversation)).toEqual({ level, without })
  })
})

describe('lastTurn', () => {
  it('takes the calls of the last answered turn, past a pending user message', () => {
    const msgs: ChatMessage[] = [
      user(1),
      answer(2, 100, 10, 1000),
      user(3),
      answer(4, 900, 20, 500, 8192),
      { seq: 5, role: 'tool', content: '{}', sensitivity: 'public', created_at: at },
      answer(6, 1200, 30, 1000, 8192),
      { ...user(-1) }, // the optimistic message of a turn in flight
    ]
    expect(lastTurn(msgs).map((c) => c.prompt_tokens)).toEqual([900, 1200])
    expect(lastTurn(msgs)[1].window).toBe(8192)
  })

  it('is empty before the first answer', () => {
    expect(lastTurn([user(1)])).toEqual([])
  })
})

describe('usageText', () => {
  it('shows the last prompt against the window, the turn answer tokens and their speed', () => {
    expect(usageText([{ prompt_tokens: 900, completion_tokens: 20, duration_ms: 500 }, { prompt_tokens: 1200, completion_tokens: 30, duration_ms: 1000, window: 8192 }])).toBe(
      'Context 1200 / 8192 tok · answer 50 tok · 33.3 tok/s',
    )
  })

  it('leaves out what the backend did not report', () => {
    expect(usageText([{ prompt_tokens: 40, completion_tokens: 5 }])).toBe('Context 40 tok · answer 5 tok')
    expect(usageText([])).toBeNull()
    // A wire without usage stores 0 for both counts: no numbers, not zeros.
    expect(usageText([{ prompt_tokens: 0, completion_tokens: 0, duration_ms: 800, window: 8192 }])).toBeNull()
  })
})

describe('floorText', () => {
  it('names the results, their scopes, the floor and the level they go out at', () => {
    const one: FloorCheck = { state: 'below', results: 1, floor: 'internal', route: 'public', scopes: ['tfr:a'] }
    expect(floorText(one)).toBe("1 earlier tool result from tfr:a is below today's floor (internal); this chat sends it at public.")
    const two: FloorCheck = { state: 'below', results: 2, floor: 'personal', route: 'internal', scopes: ['a', 'b'] }
    expect(floorText(two)).toBe("2 earlier tool results from a, b are below today's floor (personal); this chat sends them at internal.")
  })

  it('says when the floor cannot be read, and nothing when the check is ok', () => {
    expect(floorText({ state: 'unreadable', route: 'public' })).toMatch(/^Sensitivity floors unreadable/)
    expect(floorText({ state: 'ok', route: 'public' })).toBeNull()
    expect(floorText(null)).toBeNull()
  })
})

describe('floorKey', () => {
  it('is the same warning only for the same session and the same facts', () => {
    const f: FloorCheck = { state: 'below', results: 1, floor: 'internal', route: 'public', scopes: ['a'] }
    expect(floorKey('s1', f)).toBe(floorKey('s1', { ...f }))
    expect(floorKey('s1', f)).not.toBe(floorKey('s2', f))
    expect(floorKey('s1', f)).not.toBe(floorKey('s1', { ...f, results: 2 }))
  })
})

describe('statusLine', () => {
  it('reads the live turn while it runs, else the last stored one', () => {
    const s = new ChatStore(() => 'k')
    s.messages = [user(1), answer(2, 900, 20, 500, 8192)]
    expect(statusLine(s).usage).toBe('Context 900 / 8192 tok · answer 20 tok · 40.0 tok/s')
    s.applyEvent('backend', { backend: 'b', model: 'm', trust: 'public', tools_active: false, fallback: false, window: 4096 })
    s.applyEvent('usage', { iteration: 1, prompt_tokens: 1000, completion_tokens: 10, draft_accept: 0, duration_ms: 250 })
    expect(statusLine(s).usage).toBe('Context 1000 / 4096 tok · answer 10 tok · 40.0 tok/s')
  })

  it('mutes the warning the user sent past, and only that one', () => {
    const s = new ChatStore(() => 'k')
    const f: FloorCheck = { state: 'below', results: 1, floor: 'internal', route: 'public', scopes: ['a'] }
    s.currentId = 's1'
    s.floor = f
    expect(statusLine(s)).toMatchObject({ warning: floorText(f), sent: false })
    s.floorSent = floorKey('s1', f)
    expect(statusLine(s).sent).toBe(true)
    s.floor = { ...f, results: 2 }
    expect(statusLine(s).sent).toBe(false)
  })
})
