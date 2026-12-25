// The confirm button after a confirm that failed: it stays for a lost answer
// and a server fault, which spend nothing on the server, and goes for a verdict
// (refused, expired, executed). The click itself is out of reach of a server
// render, so the rule is a function (see VaultForm.svelte.test.ts).

import { describe, expect, it } from 'vitest'
import { phaseAfterFailure } from './ConfirmCard.svelte'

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
