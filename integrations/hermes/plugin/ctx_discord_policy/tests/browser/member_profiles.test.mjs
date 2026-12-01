// 4.1.0: the operator's additional settings for member profiles (member_profile_keys) on the Operators page.
// Suggestions come from GET /v1/member-profile-keys; what is typed is saved as it is and the backend refuses an
// entry that cannot be allowed (settings_io.validate), with the reason shown at the field.
import { afterEach, test } from 'node:test'

import { BOT, GUILD, guildDetail, keySuggestions, policy, profileChoices, routes, settingsBody } from './fixtures.mjs'
import {
  $, $$, assert, button, byText, cleanup, click, consoleErrors, document, focus, httpError, keydown, memoryStorage, mount,
  settle, text, type
} from './harness.mjs'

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

// ── choosing profiles on the server page (the policy store only) ─────────────────────────────────────

const GPATH = `/v1/guilds/${BOT}/${GUILD}`
const picked = () => memoryStorage({ server: { bot: BOT, guild: GUILD } })
const optionsIn = (container, id) => $$(container, `#${id}-listbox [role="option"]`)

async function addRole(container, name) {
  const input = $(container, '#dsp-field-managers-role_ids')
  await focus(input)
  await type(input, name)
  await keydown(input, 'ArrowDown')
  await keydown(input, 'Enter')
}

const sectionSave = (container, key) => {
  const section = document.getElementById(`dsp-section-${key}`).closest('section')
  return $$(section, 'button').find((b) => text(b) === 'Save')
}

async function openChooser(container, id) {
  const input = $(container, '#' + id)
  await focus(input)
  await click(input)
  return input
}

test('the members’ chooser offers the profiles that pass once prepared and shows the others as not offered', async () => {
  const { container } = await mount('Servers', { routes: routes(), storage: picked() })
  assert.ok($(container, '#dsp-profiles'), 'the chooser is rendered')
  await openChooser(container, 'dsp-pf-members')
  const options = optionsIn(container, 'dsp-pf-members')
  assert.deepEqual(options.map(text), ['fresh · passes once the plugin prepares it', 'members · passes the member-profile check',
    'members2 · passes the member-profile check',
    'wide · memory.provider is \'honcho\': an external memory provider reaches members’ turns (2 findings)'])
  assert.deepEqual(options.map((o) => o.getAttribute('aria-disabled')), [null, null, null, 'true'])
})

test('choosing a profile saves it to the policy store at once and says that an apply and a restart follow', async () => {
  const saved = guildDetail({ policy: policy({ profiles: { members: 'members2', operators: null, general: 'members',
    members_effective: 'members2', operators_effective: 'default' } }) })
  const r = routes({ [`PUT ${GPATH}/profiles`]: () => ({ guild: saved, apply_needed: true }) })
  const { container, api } = await mount('Servers', { routes: r, storage: picked() })
  const input = await openChooser(container, 'dsp-pf-members')
  await type(input, 'members2')
  await keydown(input, 'ArrowDown')
  await keydown(input, 'Enter')
  const put = api.find('PUT', `${GPATH}/profiles`)
  assert.equal(put.length, 1)
  assert.deepEqual(put[0].body, { expected_rev: guildDetail().rev, members: 'members2' })
  assert.match(text(document.getElementById('dsp-pf-status')), /^✓ Saved: members’ turns here run in members2\. Hermes’ configuration follows when an operator applies it/)
  assert.match(text(document.getElementById('dsp-pf-apply')), /only after an operator runs hermes ctx-discord-policy apply/)
  assert.ok($$(container, 'button[aria-label="Remove members2"]').length, 'the saved choice is shown')
})

test('a profile that is not offered cannot be chosen, by click or by keyboard', async () => {
  const { container, api } = await mount('Servers', { routes: routes(), storage: picked() })
  const input = await openChooser(container, 'dsp-pf-members')
  const wide = optionsIn(container, 'dsp-pf-members').filter((o) => /^wide/.test(text(o)))[0]
  await click(wide)
  await type(input, 'wide')
  await keydown(input, 'ArrowDown')
  await keydown(input, 'Enter')
  assert.equal(api.find('PUT', `${GPATH}/profiles`).length, 0)
})

test('a refusal of the backend is shown at the field', async () => {
  const r = routes({ [`PUT ${GPATH}/profiles`]: httpError(422, { error: { code: 'refused', field: 'profiles.operators',
    message: 'Not saved: profile \'members\' is chosen both for members and for operators' } }) })
  const { container } = await mount('Servers', { routes: r, storage: picked() })
  const input = await openChooser(container, 'dsp-pf-operators')
  await type(input, 'members')
  await keydown(input, 'ArrowDown')
  await keydown(input, 'Enter')
  assert.equal(text(document.getElementById('dsp-pf-operators-error')), '✕ Not saved: profile \'members\' is chosen both for members and for operators')
  assert.equal(input.getAttribute('aria-invalid'), 'true')
})

test('the bot-wide members’ profile is written over the value the page read', async () => {
  const r = routes({ [`PUT /v1/bots/${BOT}/general-profile`]: (req) => ({ general_profile: req.body.profile, apply_needed: true }) })
  const { container, api } = await mount('Servers', { routes: r, storage: picked() })
  const input = await openChooser(container, 'dsp-pf-general')
  await type(input, 'fresh')
  await keydown(input, 'ArrowDown')
  await keydown(input, 'Enter')
  assert.deepEqual(api.find('PUT', `/v1/bots/${BOT}/general-profile`)[0].body, { expected: 'members', profile: 'fresh' })
  assert.match(text(document.getElementById('dsp-pf-status')), /^✓ Saved: the bot-wide members’ profile is fresh\./)
})

test('saving the bot-wide members’ profile keeps a section saved while it was under way', async () => {
  // The bot-wide save starts, a section's save completes (rev 8), then the bot-wide save completes: the page keeps
  // the section's revision and value, and the next save is sent over rev 8 (red before: the bot-wide save put back
  // the detail it started from, rev 7, and the next save conflicted).
  let release
  const held = new Promise((resolve) => { release = resolve })
  const r = routes({
    [`PUT /v1/bots/${BOT}/general-profile`]: async (req) => {
      await held
      return { general_profile: req.body.profile, apply_needed: true }
    },
    [`PATCH ${GPATH}`]: (req) => ({ guild: guildDetail({ rev: 8, settings: { rev: 8,
      managers: { mode: 'discord_admins', role_ids: req.body.changes['managers.role_ids'] } } }), warnings: [] })
  })
  const { container, api } = await mount('Servers', { routes: r, storage: picked() })
  const input = await openChooser(container, 'dsp-pf-general')
  await type(input, 'fresh')
  await keydown(input, 'ArrowDown')
  await keydown(input, 'Enter')
  assert.equal(api.find('PUT', `/v1/bots/${BOT}/general-profile`).length, 1)
  await addRole(container, 'Help')
  await click(sectionSave(container, 'managers'))
  assert.equal(text(document.getElementById('dsp-section-managers-status')), '✓ Saved (rev 8).')
  release()
  await settle()
  assert.match(text(document.getElementById('dsp-pf-status')), /^✓ Saved: the bot-wide members’ profile is fresh\./)
  assert.ok(byText(container, 'span', '● active · rev 8'), 'the section’s revision stays')
  assert.ok($$(container, 'button[aria-label="Remove fresh"]').length, 'the bot-wide choice is shown')
  const managers = document.getElementById('dsp-section-managers').closest('section')
  assert.ok($$(managers, 'button').some((b) => /^Remove .*Helpers/.test(b.getAttribute('aria-label') || '')),
    'the section’s saved value stays')
  await addRole(container, 'Moder')
  await click(sectionSave(container, 'managers'))
  const patches = api.find('PATCH', GPATH)
  assert.equal(patches.length, 2)
  assert.equal(patches[1].body.expected_rev, 8)
})

test('without a profile that can be chosen the chooser says what to do', async () => {
  const { container } = await mount('Servers', { routes: routes({ 'GET /v1/profiles': profileChoices({ eligible: [] }) }),
    storage: picked() })
  assert.match(text($(container, '#dsp-profiles')), /No profile passes the member-profile check once prepared\. On the host, create one/)
})

test('no React warnings were logged', () => {
  assert.deepEqual(consoleErrors, [])
})
