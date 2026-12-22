import { test, expect, type Page, type Route } from '@playwright/test'
import { seedSession, gotoArea, trackPageErrors } from './fixtures'

// Backend pool, issue #708. (1) The backend dialog can give the confirm a ctx
// model key on a plain http:// base_url needs: it knows only the secret's
// name, so the server's 400 opens the checkbox, and the box covers the one
// host and key the server refused. (2) `test` sends probe "models" and shows
// what each model answered and the chat model's window; `reach` asks the base
// URL alone.

const REFUSAL =
  'base_url is plain http:// and the secret named by api_key_ref holds a ctx model key (ctxm_) — every call would ' +
  'carry the key unencrypted; requires confirm_plaintext_credential:true (or an https:// base_url)'

const ROW = {
  id: 'b-chat',
  name: 'chat-primary',
  base_url: 'http://gpu:8000',
  protocol: 'openai',
  provider_class: 'generic',
  api_key_ref: '',
  trust: 'full-trust',
  locality: 'lan',
  scope: '_global',
  roles: ['synthesis', 'chat'],
  model_map: { default: { model: 'qwen5' } },
  timeouts: {},
  num_ctx: 0,
  priority: 100,
  enabled: true,
  extra_headers: {},
  extra_body: {},
  limits: {},
  metadata: {},
  disable_profiles: [],
  effective_state: 'active',
  cooldown_remaining_s: 0,
  consecutive_fails: 0,
}

interface Sent {
  action: string
  id?: string
  data?: Record<string, unknown>
}

/** The manage surface as handler/backends_plaintext.go judges it: a create
 *  whose key the server knows as a ctx model key is a 400 without the confirm
 *  on an http:// base_url. */
async function installManage(page: Page): Promise<Sent[]> {
  const sent: Sent[] = []
  await page.route('**/api/manage', async (route: Route) => {
    const body = route.request().postDataJSON() as Sent
    const data = body.data ?? {}
    if (body.action === 'backend-list') return route.fulfill({ json: { success: true, backends: [ROW] } })
    if (body.action === 'backend-create') {
      sent.push(body)
      if (String(data.base_url).startsWith('http://') && data.confirm_plaintext_credential !== true) {
        return route.fulfill({ status: 400, json: { success: false, error: REFUSAL } })
      }
      return route.fulfill({ json: { success: true, backend: ROW } })
    }
    if (body.action === 'backend-test') {
      sent.push(body)
      if (data.probe !== 'models') {
        return route.fulfill({ json: { success: true, reachable: true, latency_ms: 3, checks: { base_url: 'ok' } } })
      }
      return route.fulfill({
        json: {
          success: true,
          reachable: true,
          latency_ms: 12,
          checks: { base_url: 'ok', model_qwen5: 'error: bad_request' },
          models: [
            {
              model: 'qwen5',
              kind: 'chat',
              roles: ['synthesis', 'chat'],
              check: 'error: bad_request',
              served: false,
              served_models: ['harrier-oss-v1-0.6b'],
            },
          ],
          window: { declared: 0, tokens: 0, reason: 'not_listed', fallback: 0 },
        },
      })
    }
    return route.fallback()
  })
  return sent
}

test.describe('backend pool — probe and plaintext confirm (#708)', () => {
  test('the dialog gives the confirm for the host and key the server refused', async ({ page }) => {
    const errors = trackPageErrors(page)
    await seedSession(page, { role: 'server-admin', theme: 'dark' })
    const sent = await installManage(page)
    await gotoArea(page, '/settings/backends')
    await page.getByRole('button', { name: '+ new backend' }).click()

    const dialog = page.getByRole('dialog')
    await dialog.getByPlaceholder(/stable handle/).fill('peer')
    const baseURL = dialog.getByPlaceholder('http://host:port')
    await baseURL.fill('http://peer:8080')
    await dialog.getByPlaceholder(/secret name/).fill('peer-key')
    const box = dialog.getByRole('checkbox', { name: /send this ctx model key unencrypted/ })
    await expect(box).toHaveCount(0)
    await dialog.getByRole('button', { name: 'Create' }).click()

    await expect(dialog.getByRole('alert')).toContainText('confirm_plaintext_credential')
    await expect(box).not.toBeChecked()
    await box.check()

    // Another host is another question: the box is gone, the confirm with it.
    await baseURL.fill('http://other:8080')
    await expect(box).toHaveCount(0)
    await dialog.getByRole('button', { name: 'Create' }).click()
    await expect(box).not.toBeChecked()
    expect(sent.at(-1)?.data?.confirm_plaintext_credential).toBeUndefined()

    await box.check()
    await dialog.getByRole('button', { name: 'Create' }).click()
    await expect(dialog).toHaveCount(0)
    expect(sent).toHaveLength(3)
    expect(sent.at(-1)?.data).toMatchObject({ base_url: 'http://other:8080', confirm_plaintext_credential: true })
    expect(errors, errors.join('\n')).toEqual([])
  })

  test('test names the model and the window, reach asks the base URL alone', async ({ page }) => {
    const errors = trackPageErrors(page)
    await seedSession(page, { role: 'server-admin', theme: 'dark' })
    const sent = await installManage(page)
    await gotoArea(page, '/settings/backends')
    const group = page.locator('tbody[data-id="b-chat"]')

    await group.getByRole('button', { name: 'test', exact: true }).click()
    await expect(group).toContainText('chat qwen5: not served — it serves harrier-oss-v1-0.6b')
    await expect(group).toContainText('window: none declared')
    await expect(group).not.toContainText('model_qwen5')
    expect(sent.at(-1)).toEqual({ action: 'backend-test', id: 'b-chat', data: { probe: 'models' } })

    await group.getByRole('button', { name: 'reach', exact: true }).click()
    await expect(group).toContainText('base_url: ok')
    await expect(group).not.toContainText('qwen5')
    expect(sent.at(-1)).toEqual({ action: 'backend-test', id: 'b-chat' })
    expect(errors, errors.join('\n')).toEqual([])
  })
})
