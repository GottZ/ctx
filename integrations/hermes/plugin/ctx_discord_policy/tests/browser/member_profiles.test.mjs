// 4.1.0: the operator's additional settings for member profiles (member_profile_keys) on the Operators page.
// Suggestions come from GET /v1/member-profile-keys; what is typed is saved as it is and the backend refuses an
// entry that cannot be allowed (settings_io.validate), with the reason shown at the field.
import { afterEach, test } from 'node:test'

import { keySuggestions, routes, settingsBody } from './fixtures.mjs'
import { $, $$, assert, button, cleanup, click, consoleErrors, document, focus, httpError, keydown, mount, text, type } from './harness.mjs'

afterEach(cleanup)

const KEYS = '#dsp-op-keys'
const optionsOf = (container) => $$(container, `${KEYS}-listbox [role="option"]`).map(text)
const groupsOf = (container) => $$(container, `${KEYS}-listbox [role="presentation"]`).map(text)

test('the field suggests what member profiles carry first, with why, and the plugin’s deliberate gaps', async () => {
  const { container } = await mount('Operators', { routes: routes() })
  const input = $(container, KEYS)
  assert.ok(input, 'the field is rendered')
  assert.equal(text(document.getElementById(input.getAttribute('aria-labelledby'))), 'Additional settings a member profile may carry')
  await focus(input)
  await click(input)
  assert.deepEqual(groupsOf(container), ['Carried by your member profiles', 'Left to you by the plugin',
    'Other settings of this Hermes'])
  const shown = optionsOf(container)
  assert.match(shown[0], /^curator · carried by members · a background fork/)
  assert.match(shown[1], /^env:MY_PROVIDER_REGION · carried by members$/)
  assert.match(shown[2], /^display\.runtime_footer · the footer field cwd shows a host path$/)
})

test('choosing a suggestion and typing a key path both save the list as entered', async () => {
  const r = routes({ 'PUT /v1/settings': (req) => ({ values: { ...settingsBody().values, ...req.body.values }, digest: 'digest-2',
    written: Object.keys(req.body.values), apply_needed: false, ineffective: { member_profile_keys: [] } }) })
  const { container, api } = await mount('Operators', { routes: r })
  const input = $(container, KEYS)
  await focus(input)
  await type(input, 'cura')
  await keydown(input, 'ArrowDown')
  await keydown(input, 'Enter')
  await type(input, 'agent.brand_new_knob')
  assert.equal(optionsOf(container)[0], 'Allow agent.brand_new_knob')
  await keydown(input, 'Enter')
  await click(button(container, 'Save'))
  assert.deepEqual(api.find('PUT', '/v1/settings')[0].body.values, { member_profile_keys: ['curator', 'agent.brand_new_knob'] })
  assert.match(text(container), /✓ Saved: Additional settings a member profile may carry\. Takes effect on the next turn\. Member profiles are checked with the new list from their next check on/)
})

test('an entry the backend refuses shows its reason at the field and nothing is saved', async () => {
  const r = routes({ 'PUT /v1/settings': httpError(422, { error: { code: 'invalid', field: 'member_profile_keys',
    message: 'hooks cannot be allowed: hooks is locked: hooks of the profile run commands.' } }) })
  const { container, api } = await mount('Operators', { routes: r })
  const input = $(container, KEYS)
  await focus(input)
  await type(input, 'hooks')
  await keydown(input, 'Enter')
  await click(button(container, 'Save'))
  assert.equal(api.find('PUT', '/v1/settings').length, 1)
  assert.equal(text(document.getElementById('dsp-op-keys-error')), '✕ hooks cannot be allowed: hooks is locked: hooks of the profile run commands.')
  assert.equal(input.getAttribute('aria-invalid'), 'true')
  assert.match(input.getAttribute('aria-describedby'), /dsp-op-keys-error/)
})

test('entries that count for nothing are marked as such, with the reason', async () => {
  const body = settingsBody({ ineffective: { member_profile_keys: [{ entry: 'secrets', why: 'secrets is locked: runs a secret manager’s command' }] } })
  body.values.member_profile_keys = ['curator', 'secrets']
  const { container } = await mount('Operators', { routes: routes({ 'GET /v1/settings': body }) })
  const chips = $$(container, 'button[aria-label^="Remove "]').map((b) => b.getAttribute('aria-label'))
  assert.ok(chips.includes('Remove curator') && chips.includes('Remove secrets (no effect)'), chips.join('|'))
  assert.equal(text(document.getElementById('dsp-op-keys-noeffect')), '⚠ secrets has no effect: secrets is locked: runs a secret manager’s command')
})

test('without Hermes’ list or without the suggestion route a key path can still be typed', async () => {
  let { container } = await mount('Operators', { routes: routes({ 'GET /v1/member-profile-keys': keySuggestions({
    hermes: false, note: 'Hermes’ own list of settings cannot be read here. Any other key path can be typed.' }) }) })
  assert.match(text(container), /ⓘ Hermes’ own list of settings cannot be read here\. Any other key path can be typed\./)
  await cleanup()
  ;({ container } = await mount('Operators', { routes: routes({ 'GET /v1/member-profile-keys': httpError(500, {
    error: { code: 'internal', message: 'Something went wrong on the host.' } }) }) }))
  assert.match(text(container), /ⓘ Suggestions cannot be loaded \(Something went wrong on the host\.\)\. Any key path can be typed\./)
  const input = $(container, KEYS)
  await focus(input)
  await type(input, 'cron')
  assert.equal(optionsOf(container)[0], 'Allow cron')
})

test('no React warnings were logged', () => {
  assert.deepEqual(consoleErrors, [])
})
