// The confirm button after a confirm that failed: it stays for a lost answer
// and a server fault, which spend nothing on the server, and goes for a verdict
// (refused, expired, executed). The click itself is out of reach of a server
// render, so the rule is a function (see VaultForm.svelte.test.ts).

import { describe, expect, it, vi } from 'vitest'

// The thread's messages are not under test, and their sanitizer needs a DOM.
vi.mock('../../lib/markdown/markdown', () => ({ renderMarkdown: (s: string) => s }))

import { render } from 'svelte/server'
import { ChatStore } from '../../lib/chat/store.svelte'
import MessageList from './MessageList.svelte'
import ConfirmCard, { phaseAfterFailure, storedAt } from './ConfirmCard.svelte'

describe('phaseAfterFailure', () => {
  it.each([
    [0, 'open'],
    [500, 'open'],
    [503, 'open'],
    [404, 'failed'],
    [409, 'failed'],
    [422, 'failed'],
  ] as const)('status %i leaves the card %s', (status, phase) => {
    expect(phaseAfterFailure(status)).toBe(phase)
  })
})

// The card names the level its block is stored at, and says so in one sentence
// when the conversation is why (issue #750).
describe('the level on the card', () => {
  const text = (sensitivity: string, without: string | undefined, conversation: string, stored?: string): string =>
    render(ConfirmCard, {
      props: {
        staged: {
          payload_hash: '0123456789abcdef', op: 'update', scope: 's', category: 'c', title: 't', content_preview: '', content_chars: 0,
          expires_at: null, sensitivity, sensitivity_without: without, stored,
        },
        conversation,
      },
    }).body.replace(/<[^>]*>/g, '')

  it('names the level, and no reason, for one the conversation did not raise', () => {
    const t = text('internal', undefined, 'public')
    expect(t).toContain('sensitivity internal')
    expect(t).not.toContain('conversation')
  })

  it.each([
    ['at the stage', 'credentials', 'internal', 'credentials'],
    ['since the stage', 'internal', undefined, 'credentials'],
  ])('says why it is above the write\'s own, raised %s', (_when, sensitivity, without, conversation) => {
    const t = text(sensitivity, without, conversation)
    expect(t).toContain('sensitivity credentials')
    expect(t).toContain('The level of this conversation; without it the block would be at internal.')
  })

  it('shows the level the server kept of the confirm when the conversation is loaded again', () => {
    const t = text('internal', undefined, 'credentials', 'internal')
    expect(t).toContain('✓ saved')
    expect(t).not.toContain('Confirm &')
    expect(t).toContain('sensitivity internal')
    expect(t).not.toContain('conversation')
  })

  it('keeps the level the confirm answered when the conversation rises later', () => {
    storedAt['0123456789abcdef'] = 'internal'
    const t = text('internal', undefined, 'credentials')
    delete storedAt['0123456789abcdef']
    expect(t).toContain('sensitivity internal')
    expect(t).not.toContain('conversation')
  })

  it('the thread hands every card the level of its conversation, stored or in view', () => {
    const staged = {
      payload_hash: '0123456789abcdef', op: 'store', scope: 's', category: 'c', title: 't', content_preview: '', content_chars: 0,
      expires_at: null, sensitivity: 'internal',
    }
    const thread = (store: ChatStore): string => render(MessageList, { props: { store } }).body.replace(/<[^>]*>/g, '')
    const stored = new ChatStore(() => null)
    stored.messages = [
      { seq: 1, role: 'assistant', content: '', sensitivity: 'public', created_at: '', tool_calls: [{ id: 'c1', type: 'function', function: { name: 'ctx_store', arguments: '{}' } }] },
      { seq: 2, role: 'tool', content: JSON.stringify({ staged }), sensitivity: 'public', tool_call_id: 'c1', tool_name: 'ctx_store', created_at: '' },
      { seq: 3, role: 'user', content: 'q', sensitivity: 'credentials', created_at: '' },
    ]
    expect(thread(stored)).toContain('sensitivity credentials')
    const live = new ChatStore(() => null)
    const result = { iteration: 1, ok: true, duration_ms: 1, chars: 1, truncated: false, summary: '', blocks: [] }
    live.liveTools = [{ iteration: 1, id: 'c1', name: 'ctx_store', result: { ...result, id: 'c1', name: 'ctx_store', staged } }]
    live.liveLevel = 'credentials'
    expect(thread(live)).toContain('sensitivity credentials')
  })
})
