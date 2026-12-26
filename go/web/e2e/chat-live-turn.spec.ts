import { test, expect, type Page } from '@playwright/test'
import { seedSession, gotoArea, sseRoute, trackPageErrors, type SseFrame } from './fixtures'

// A chat turn after its stream (issue #750): what the model wrote stays on
// screen until the stored turn has replaced it. That the store keeps it is
// pinned in src/lib/chat/floor.svelte.test.ts, that the thread shows it here.

const ID = '019ec000-0000-7000-8000-00000000750a'
const BEGUN: SseFrame[] = [
  { event: 'session', data: { session_id: ID, user_seq: 1 } },
  { event: 'backend', data: { backend: 'chat-primary', model: 'm', trust: 'full-trust', tools_active: false, fallback: false, window: 8192 } },
  { event: 'delta', data: { text: 'The backoff doubles.' } },
]

/** Asks one question; frames is the turn, and the session cannot be read afterwards. */
async function ask(page: Page, frames: SseFrame[]): Promise<void> {
  await seedSession(page, { role: 'member', theme: 'dark' })
  await sseRoute(page, '**/api/chat/stream', frames)
  await page.route(`**/api/chat/sessions/${ID}`, (route) => route.fulfill({ status: 502, json: { success: false, error: 'bad gateway' } }))
  await gotoArea(page, '/chat')
  await page.getByLabel('message').fill('How does the backoff grow?')
  await page.getByLabel('message').press('Enter')
  await expect(page.locator('.thread .msg.user')).toContainText('How does the backoff grow?')
  await expect(page.getByRole('button', { name: 'Send' })).toBeVisible() // the stream has ended
}

test.describe('chat: a turn after its stream (#750)', () => {
  test('the answer and its numbers stay when the session cannot be read again', async ({ page }) => {
    const errors = trackPageErrors(page)
    await ask(page, [
      ...BEGUN,
      { event: 'usage', data: { iteration: 1, prompt_tokens: 1200, completion_tokens: 30, draft_accept: 0, duration_ms: 1000 } },
      { event: 'done', data: { finish_reason: 'stop', assistant_seq: 2, iterations: 1, total_ms: 1000 } },
    ])
    await expect(page.locator('.thread .msg.assistant')).toContainText('The backoff doubles.')
    await expect(page.locator('.composer .status')).toContainText('Context 1200 / 8192 tok')
    expect(errors, errors.join('\n')).toEqual([])
  })

  test('a failed turn shows the partial its notice speaks of', async ({ page }) => {
    const errors = trackPageErrors(page)
    await ask(page, [...BEGUN, { event: 'error', data: { code: 'backend_unavailable', backend: 'chat-primary', retryable: true } }])
    await expect(page.locator('.thread .turn-error')).toContainText('The partial above is kept')
    await expect(page.locator('.thread .msg.assistant')).toContainText('The backoff doubles.')
    await expect(page.locator('.thread .cursor')).toHaveCount(0) // nothing is being written any more
    expect(errors, errors.join('\n')).toEqual([])
  })
})
