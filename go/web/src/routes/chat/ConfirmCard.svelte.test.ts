// The confirm button after a confirm that failed: it stays for a lost answer
// and a server fault, which spend nothing on the server, and goes for a verdict
// (refused, expired, executed). The click itself is out of reach of a server
// render, so the rule is a function (see VaultForm.svelte.test.ts).

import { describe, expect, it } from 'vitest'
import { render } from 'svelte/server'
import ConfirmCard, { phaseAfterFailure } from './ConfirmCard.svelte'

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
  const text = (sensitivity: string, without: string | undefined, conversation: string): string =>
    render(ConfirmCard, {
      props: {
        staged: {
          payload_hash: '0123456789abcdef', op: 'update', scope: 's', category: 'c', title: 't', content_preview: '', content_chars: 0,
          expires_at: null, sensitivity, sensitivity_without: without,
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
})
