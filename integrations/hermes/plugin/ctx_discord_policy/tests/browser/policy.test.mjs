// API 2 (ctx_discord_policy 4.0): what an operator sets is shown read-only and never written from the page; the
// overview carries the dry run of the operator's "apply" and why a server's members are not let in yet; the
// gateway's read-only plugin RPC is only a fallback for live data, through four read methods.
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { afterEach, test } from 'node:test'

import {
  ALICE, BOT, GUILD, GUILD2, GUILD3, OPAL, ROLE_MEMBERS, ch, configuration, directory, directoryChannels, directoryRoles,
  fakeRpc, guildDetail, meta, noDirectory, overview, overviewGuild, policy, previewBody, routes, settingsBody, unboundGuild
} from './fixtures.mjs'
import {
  $, $$, assert, button, byText, cleanup, click, consoleErrors, document, focus, httpError, keydown, memoryStorage, mount,
  repoRoot, text, type
} from './harness.mjs'

const GUILD_PATH = `/v1/guilds/${BOT}/${GUILD}`
const picked = () => memoryStorage({ server: { bot: BOT, guild: GUILD } })
const ro = (key) => document.getElementById('dsp-ro-' + key.replace(/[^A-Za-z0-9_-]/g, '-'))
const FORBIDDEN = (c) => /\/state$/.test(c.bare) || c.bare.startsWith('/v1/status') || c.bare.startsWith('/v1/hermes')

afterEach(cleanup)

// ── the read-only panel on the server detail ─────────────────────────────────────────────────────────

test('the panel shows state, member role, profiles, the check and admission with the way to act', async () => {
  const { container } = await mount('Servers', { routes: routes(), storage: picked() })
  const panel = $(container, '#dsp-policy')
  assert.ok(panel, 'the read-only panel is rendered')
  assert.equal(text(document.getElementById(panel.getAttribute('aria-labelledby'))), 'Set by an operator')
  assert.match(text(panel), /Set by an operator in Discord \(\/policy\) or on the host \(hermes ctx-discord-policy\): these change Hermes' configuration\./)
  assert.match(text(ro('state')), /^● active/)
  assert.match(text(ro('state')), /Whether the policy applies in this server\.$/, 'the backend’s help is shown with the value')
  assert.match(text(ro('admission.member_role')), /^@Members/)
  assert.match(text(ro('profiles.members')), /^members \(bot-wide default\)/)
  assert.match(text(ro('profiles.operators')), /^default \(bot-wide default\)/)
  assert.equal(text(ro('member_check')), '✓ check ok')
  assert.equal(text(ro('admission')), '✓ members are let in')
  assert.equal(text(ro('conversation.ambient_channels')), '#general, #memes')
  assert.equal(text(ro('conversation.excluded_channels')), '#mod-log')
  assert.equal(text(ro('identity.wake_names')), 'lamp')
  assert.match(text($(panel, '#dsp-policy-how')), /in Discord with \/policy or on the host with hermes ctx-discord-policy\. This page never changes Hermes' configuration\./)
  const labels = $$(panel, 'dt').map(text)
  assert.deepEqual(labels, ['State', 'Member role', 'Members’ profile', 'Member-profile check', 'Operators’ profile',
    'Members let in', 'Conversation channels', 'Excluded channels', 'Names that wake it'])
})

test('a pending server says what pending means and why its members are not let in yet', async () => {
  const reason = 'the server’s route is new; restart the gateway, then finish'
  const detail = guildDetail({ state: 'pending', settings: { state: 'pending' },
    policy: { state: 'pending', member_role: null, member_role_name: null,
      profiles: { members: 'guests', operators: 'work', members_effective: 'guests', operators_effective: 'work' },
      member_check: { profile: 'guests', ok: false, problems: ['toolsets include terminal', 'no config.yaml'] },
      admission: { admitted: false, pending: reason } } })
  const { container } = await mount('Servers', { routes: routes({ [`GET ${GUILD_PATH}`]: detail }), storage: picked() })
  assert.match(text(ro('state')), /^◔ pending: its routes are written, but its members are not let in until an operator finishes the activation after a gateway restart\./)
  assert.match(text(ro('admission.member_role')), /^not chosen/)
  assert.match(text(ro('profiles.members')), /^guests(?! \(bot-wide)/)
  assert.match(text(ro('profiles.operators')), /^work(?! \(bot-wide)/)
  assert.equal(text(ro('member_check')), '⚠ check found 2 problems: toolsets include terminal; no config.yaml')
  assert.equal(text(ro('admission')), '◔ members are not let in yet: ' + reason)
  assert.ok(byText(container, 'span', '◔ pending · rev 7'), 'the title line names the state too')
})

test('the member role without a known name shows its id; channel ids the directory lacks stay ids', async () => {
  const detail = guildDetail({ settings: { conversation: { ambient_channels: [ch(1), '300000000000000099'],
    excluded_channels: [], language: 'x' } }, policy: { member_role_name: null } })
  await mount('Servers', { routes: routes({ [`GET ${GUILD_PATH}`]: detail }), storage: picked() })
  assert.match(text(ro('admission.member_role')), new RegExp('^role ' + ROLE_MEMBERS))
  assert.equal(text(ro('conversation.ambient_channels')), '#general, 300000000000000099')
  assert.equal(text(ro('conversation.excluded_channels')), 'none')
})

test('the panel offers no control, and using it sends nothing but reads', async () => {
  const { container, api } = await mount('Servers', { routes: routes(), storage: picked() })
  const panel = $(container, '#dsp-policy')
  assert.deepEqual($$(panel, 'button, input, textarea, select, [role="switch"], [role="combobox"], [contenteditable], [tabindex]')
    .map((el) => el.tagName), [], 'nothing in the panel can be operated')
  const before = api.calls.length
  for (const el of $$(panel, 'dt, dd, p, h3')) {
    await click(el)
    await keydown(el, 'Enter')
    await keydown(el, ' ')
  }
  assert.deepEqual(api.calls.slice(before).filter((c) => c.method !== 'GET').map((c) => `${c.method} ${c.bare}`), [])
  assert.equal($(container, '#dsp-field-conversation-ambient_channels'), null, 'conversation channels are no form field')
  assert.equal($(container, '#dsp-field-identity-wake_names'), null, 'wake names are no form field')
  assert.equal($$(container, 'button').filter((b) => /^(Activate|Pause|Resume|Unbind|Delete settings)/.test(text(b))).length, 0,
    'no lifecycle buttons')
})

test('the panel takes the backend’s labels and help from schema.readonly', async () => {
  const { schema } = await import('./fixtures.mjs')
  const base = schema()
  const renamed = { ...base, readonly: base.readonly.map((e) => (e.path === 'state' ? { ...e, label: 'Policy state', help: 'Set by /policy.' } : e)),
    readonly_note: 'Operators set these.' }
  const { container } = await mount('Servers', { routes: routes({ 'GET /v1/schema': renamed }), storage: picked() })
  const panel = $(container, '#dsp-policy')
  assert.equal(text(document.getElementById('dsp-ro-state-label')), 'Policy state')
  assert.match(text(ro('state')), /Set by \/policy\./)
  assert.match(text(panel), /Operators set these\./)
})

// ── no page writes Hermes' configuration or asks for what API 2 removed ───────────────────────────────

test('the core holds no path to state changes, the status page or Hermes’ own catalogues', () => {
  const core = readFileSync(join(repoRoot, 'ui', 'core.js'), 'utf8')
  assert.doesNotMatch(core, /['"]\/state['"]|\/v1\/status|\/v1\/hermes|\/routing['"]/)
})

// Every enabled button of a page, each on a freshly mounted page, followed by every button that click brings up
// (confirmations, the guidance editor, a Save that became enabled), then a poll round.
const labelOf = (b) => b.getAttribute('aria-label') || text(b)
async function clickEverything(page) {
  const options = () => ({ routes: routes(), storage: picked(), rpc: fakeRpc().rpc })
  const first = await mount(page, options())
  const count = $$(first.container, 'button').length
  await cleanup()
  const calls = []
  let clicked = 0
  for (let i = 0; i < count; i++) {
    const m = await mount(page, options())
    const buttons = $$(m.container, 'button')
    const known = new Set(buttons.filter((b) => !b.disabled).map(labelOf))
    if (buttons[i] && !buttons[i].disabled) {
      await click(buttons[i])
      clicked += 1
      const seen = new Set()
      for (let k = 0; k < 40; k++) {
        const next = $$(m.container, 'button').find((b) => !b.disabled && !known.has(labelOf(b)) && !seen.has(labelOf(b)))
        if (!next) break
        seen.add(labelOf(next))
        await click(next)
        clicked += 1
      }
    }
    await m.timers.advance(31000)
    calls.push(...m.api.calls)
    await cleanup()
  }
  return { calls, clicked }
}

test('no page ever asks for .../state, /v1/status or /v1/hermes/*, whatever is clicked', async () => {
  for (const page of ['Overview', 'Servers', 'Operators', 'Activity']) {
    const { calls, clicked } = await clickEverything(page)
    assert.ok(clicked > 0, page + ': buttons were clicked')
    assert.deepEqual(calls.filter(FORBIDDEN).map((c) => `${c.method} ${c.bare}`), [], page)
  }
})

test('the core sends the gateway nothing but the four read methods, and survives a failing rpc', async () => {
  const rpc = fakeRpc({ 'members.search': new Error('closed'), 'users.resolve': { users: {} } })
  const { ui } = await mount('Overview', { routes: routes(), rpc: rpc.rpc })
  for (const method of ['config.set', 'plugin.ctx_discord_policy.members.search', 'policy.activate', 'directory.write']) {
    assert.equal(await ui.util.askRpc(method, { bot: BOT }), null, method)
  }
  assert.deepEqual(rpc.calls, [], 'no other method reached the gateway')
  assert.equal(await ui.util.askRpc('members.search', { bot: BOT, guild: GUILD, q: 'al' }), null, 'an error reads as null')
  assert.deepEqual(await ui.util.askRpc('users.resolve', { bot: BOT, ids: [ALICE] }), { users: {} })
  assert.deepEqual(rpc.calls.map((c) => c.method), ['members.search', 'users.resolve'])
})

// ── overview: configuration and admission ─────────────────────────────────────────────────────────────

test('the overview lists the changes an operator still has to apply, a needed restart, problems and notes', async () => {
  const conf = configuration({ changes: ['default: discord.allowed_roles += 400000000000000004',
    'default: profile_routes + ctx_discord_policy:server:200000000000000001:members'],
  problems: ['profile guests: toolsets include terminal'], notes: ['DISCORD_ALLOWED_USERS is set in the environment'],
  restart_needed: true })
  const ov = overview({ bots: [{ ...overview().bots[0], configuration: conf }] })
  const { container, api } = await mount('Overview', { routes: routes({ 'GET /v1/overview': ov }) })
  const notice = byText(container, '[role="status"]', /configuration differs/)
  assert.ok(notice)
  assert.match(text(notice), /^⚠ Hermes’ configuration differs from the policy \(2 changes\)\. Next step: an operator runs hermes ctx-discord-policy apply on the host, or acts in Discord with \/policy\. This page does not change it\./)
  assert.deepEqual($$(notice, 'li').map(text), conf.changes)
  assert.match(text(container), /⚠ The gateway needs a restart before Hermes uses the written configuration\./)
  assert.match(text(container), /⚠ profile guests: toolsets include terminal/)
  assert.match(text(container), /ⓘ DISCORD_ALLOWED_USERS is set in the environment/)
  assert.doesNotMatch(text(container), /matches the policy/)
  assert.deepEqual(api.calls.filter((c) => c.method !== 'GET'), [])
})

test('the overview says when the configuration could not be checked', async () => {
  const ov = overview({ bots: [{ ...overview().bots[0], configuration: configuration({ available: false,
    error: 'config.yaml of profile default is not readable' }) }] })
  const { container } = await mount('Overview', { routes: routes({ 'GET /v1/overview': ov }) })
  assert.match(text(container), /⚠ Whether Hermes’ configuration matches the policy could not be checked: config\.yaml of profile default is not readable/)
})

test('the overview shows pending servers, their member profile check and why members are not let in', async () => {
  const reason = 'the server’s route is new; restart the gateway, then finish'
  const pending = overviewGuild({ id: GUILD3, name: 'Third Place', state: 'pending', rev: 2, member_role: null,
    member_role_name: null, profiles: { members: 'guests', operators: null, members_effective: 'guests', operators_effective: 'default' },
    member_check: { profile: 'guests', ok: false, problems: ['no config.yaml'] }, admission: { admitted: false, pending: null } })
  const ov = overview({ bots: [{ ...overview().bots[0], configuration: configuration({ pending: { [GUILD3]: reason } }),
    guilds: [overviewGuild(), unboundGuild(), pending] }] })
  const { container } = await mount('Overview', { routes: routes({ 'GET /v1/overview': ov }) })
  const row = byText(container, 'li', /Third Place/)
  assert.ok(row)
  assert.match(text(row), /^◔ pending\s*Third Place\s*rev 2/)
  assert.match(text(row), /member role not chosen · members' profile guests ⚠ check found 1 problem: no config\.yaml · ◔ members are not let in yet: the server’s route is new; restart the gateway, then finish/)
  assert.match(text(container), /Pending: its routes are written, but its members are not let in until an operator finishes the activation after a gateway restart\./)
  const unbound = byText(container, 'li', /Second Server/)
  assert.doesNotMatch(text(unbound), /member role/, 'a server nobody set up shows no policy line')
})

// ── member search, user names and the directory over plugin RPC ───────────────────────────────────────

async function searchOperators(over, rpc) {
  const page = await mount('Operators', { routes: routes(over), rpc: rpc && rpc.rpc })
  const input = $(page.container, '#dsp-op-operators')
  await focus(input)
  await type(input, 'ali')
  await page.timers.advance(300)
  return { ...page, input }
}

const unavailable = (message) => ({ [`GET /v1/members/${BOT}/${GUILD}`]: httpError(503, { error: { code: 'unavailable', message } }) })

test('member search asks the gateway over rpc when the backend answers 503', async () => {
  const rpc = fakeRpc({ 'members.search': { results: [{ id: ALICE, name: 'alice', display_name: 'Alice A.', avatar: null }] } })
  const { container, input, api } = await searchOperators(unavailable('no bot token here'), rpc)
  assert.equal(api.find('GET', `/v1/members/${BOT}/${GUILD}`).length, 1, 'the backend is asked first')
  assert.deepEqual(rpc.calls, [{ method: 'members.search', params: { bot: BOT, guild: GUILD, q: 'ali' } }])
  const list = document.getElementById(input.getAttribute('aria-controls'))
  assert.equal(text($(list, '[role="option"]')), 'Alice A. · @alice · ' + ALICE)
  assert.doesNotMatch(text(container), /not available/)
})

test('member search does not ask the gateway when the backend says it is switched off', async () => {
  const rpc = fakeRpc({ 'members.search': { results: [{ id: ALICE, name: 'alice', display_name: 'Alice', avatar: null }] } })
  const { container } = await searchOperators(unavailable('member search is switched off'), rpc)
  assert.deepEqual(rpc.calls, [])
  assert.match(text(container), /Member search is not available \(member search is switched off\)\. Paste a user ID instead/)
})

test('the gateway’s answers off, busy and null each leave a way to enter an ID', async () => {
  let { container } = await searchOperators(unavailable('no bot token here'), fakeRpc({ 'members.search': { off: true, results: [] } }))
  assert.match(text(container), /Member search is not available \(member search is switched off\)/)
  await cleanup()
  ;({ container } = await searchOperators(unavailable('no bot token here'), fakeRpc({ 'members.search': { busy: true, results: [] } })))
  assert.match(text(container), /Too many searches at once; wait a moment, then type again\./)
  await cleanup()
  ;({ container } = await searchOperators(unavailable('no bot token here'), fakeRpc({ 'members.search': null })))
  assert.match(text(container), /Member search is not available \(no bot token here\)\. Paste a user ID instead/)
  await cleanup()
  ;({ container } = await searchOperators(unavailable('no bot token here'), fakeRpc({ 'members.search': new Error('socket closed') })))
  assert.match(text(container), /Member search is not available \(no bot token here\)\. Paste a user ID instead/)
  const input = $(container, '#dsp-op-operators')
  await type(input, ALICE)
  await keydown(input, 'Enter')
  assert.ok(button(container, 'Remove alice (500…)'), 'the ID is taken')
})

test('a gateway that never answers is given up after a while, silently', async () => {
  const rpc = fakeRpc({ 'members.search': () => new Promise(() => {}) })
  const { container, timers } = await searchOperators(unavailable('no bot token here'), rpc)
  assert.match(text(container), /Searching…/)
  await timers.advance(10000)
  assert.match(text(container), /Member search is not available \(no bot token here\)/)
})

test('without rpc a 503 falls back to ID entry and nothing throws', async () => {
  const { container } = await searchOperators(unavailable('no bot token here'), null)
  assert.match(text(container), /Member search is not available \(no bot token here\)\. Paste a user ID instead/)
  const { container: overviewPage } = await mount('Overview', { routes: routes() })
  assert.match(text(overviewPage), /Example Guild/)
})

test('names the backend could not give are asked from the gateway; a name it gives is used', async () => {
  const rpc = fakeRpc({ 'users.resolve': (params) => ({ users: Object.fromEntries(params.ids.map((id) => [id, { name: 'opal', display_name: 'Opal' }])) }) })
  const r = routes({ [`GET /v1/users/${BOT}`]: { users: {} } })
  const { container } = await mount('Operators', { routes: r, rpc: rpc.rpc })
  assert.deepEqual(rpc.find('users.resolve').map((c) => c.params), [{ bot: BOT, ids: [OPAL] }])
  assert.ok(button(container, 'Remove Opal (500…)'))
})

test('names the backend gave are not asked from the gateway', async () => {
  const rpc = fakeRpc({ 'users.resolve': { users: {} } })
  await mount('Operators', { routes: routes(), rpc: rpc.rpc })
  assert.deepEqual(rpc.calls, [])
})

test('without a backend directory the page takes the gateway’s live one for suggestions and names', async () => {
  const rpc = fakeRpc({ 'directory.guild': { name: 'Example Guild', icon: null, at: 1900000000, channels: directoryChannels(),
    roles: directoryRoles(), emojis: [] } })
  const r = routes({ [`GET /v1/directory/${BOT}/${GUILD}`]: noDirectory() })
  const { container } = await mount('Servers', { routes: r, storage: picked(), rpc: rpc.rpc })
  assert.deepEqual(rpc.calls, [{ method: 'directory.guild', params: { bot: BOT, guild: GUILD } }])
  assert.ok(byText(container, 'p', 'Suggestions: live from the gateway'))
  assert.equal(text(ro('conversation.ambient_channels')), '#general, #memes')
  const input = $(container, '#dsp-field-managers-role_ids')
  await focus(input)
  await keydown(input, 'ArrowDown')
  assert.equal($$(document.getElementById(input.getAttribute('aria-controls')), '[role="option"]').length, 3)
})

test('an old backend directory is replaced by the gateway’s; a fresh one is not asked for', async () => {
  const stale = fakeRpc({ 'directory.guild': { name: 'Example Guild', at: 1900000000, channels: directoryChannels(), roles: [], emojis: [] } })
  const r = routes({ [`GET /v1/directory/${BOT}/${GUILD}`]: directory({ stale: true }) })
  let { container } = await mount('Servers', { routes: r, storage: picked(), rpc: stale.rpc })
  assert.equal(stale.calls.length, 1)
  assert.ok(byText(container, 'p', 'Suggestions: live from the gateway'))
  await cleanup()
  const fresh = fakeRpc({ 'directory.guild': { channels: [], roles: [] } })
  ;({ container } = await mount('Servers', { routes: routes(), storage: picked(), rpc: fresh.rpc }))
  assert.deepEqual(fresh.calls, [])
  assert.ok(byText(container, 'p', 'Suggestions: directory of 14:30 UTC'))
})

test('a failing or empty gateway directory keeps what the backend gave', async () => {
  for (const answer of [null, new Error('no such method')]) {
    const rpc = fakeRpc({ 'directory.guild': answer })
    const r = routes({ [`GET /v1/directory/${BOT}/${GUILD}`]: noDirectory() })
    const { container } = await mount('Servers', { routes: r, storage: picked(), rpc: rpc.rpc })
    assert.ok(byText(container, 'p', 'Suggestions: IDs only'))
    assert.equal(text(ro('conversation.ambient_channels')), `${ch(1)}, ${ch(2)}`)
    await cleanup()
  }
})

test('the page sends the gateway only its four read methods', async () => {
  const rpc = fakeRpc({ 'directory.guild': null, 'members.search': null, 'users.resolve': null })
  const r = routes({ ...unavailable('no bot token here'), [`GET /v1/users/${BOT}`]: { users: {} },
    [`GET /v1/directory/${BOT}/${GUILD}`]: noDirectory() })
  let page = await mount('Servers', { routes: r, storage: picked(), rpc: rpc.rpc })
  await cleanup()
  page = await searchOperators(r, rpc)
  void page
  const methods = new Set(rpc.calls.map((c) => c.method))
  assert.ok(methods.size > 0)
  assert.deepEqual([...methods].filter((m) => !['directory.guilds', 'directory.guild', 'members.search', 'users.resolve'].includes(m)), [])
})

// ── guidance preview and the operators page ───────────────────────────────────────────────────────────

test('the preview marks an approximate capability lane and offers no worklog mode', async () => {
  const r = routes({ 'POST /v1/preview': (req) => previewBody(req.body.draft || '', { capability_source: 'approximate' }) })
  const { container, timers } = await mount('Servers', { routes: r, storage: picked() })
  await click(button(container, 'Edit guidance'))
  await timers.advance(400)
  const headings = $$(container, '#dsp-guidance-preview h5').map(text)
  assert.deepEqual(headings, ['1. Operator frame', '2. Capability lane (approximate)', '3. Conversation lane', '4. Server guidance'])
  assert.match(text(container), /ⓘ Approximate: the gateway was not asked/)
  assert.equal(button(container, 'public · worklog'), null)
  assert.deepEqual($$($(container, '#dsp-guidance-preview [data-kit="segmented"]'), 'button').map(text),
    ['public · ambient', 'public · direct', 'operator · direct'])
})

test('a runtime capability lane is not marked approximate', async () => {
  const { container, timers } = await mount('Servers', { routes: routes(), storage: picked() })
  await click(button(container, 'Edit guidance'))
  await timers.advance(400)
  assert.ok($$(container, '#dsp-guidance-preview h5').map(text).includes('2. Capability lane'))
  assert.doesNotMatch(text(container), /Approximate/)
})

test('the placeholder buttons and template list no longer offer worklog texts', async () => {
  const { container } = await mount('Servers', { routes: routes({ 'GET /v1/schema': (() => {
    const { placeholders, templates, ...rest } = routes()['GET /v1/schema']
    void placeholders
    void templates
    return rest
  })() }), storage: picked() })
  const labels = $$(container, 'label').map(text).filter((t) => / — (built-in text|replaced)$/.test(t))
  assert.deepEqual(labels, ['frame — built-in text', 'ambient — built-in text', 'direct — built-in text'])
  await click(button(container, 'Edit guidance'))
  assert.equal(button(container, 'Insert placeholder {worklog_channel}'), null)
  assert.ok(button(container, 'Insert placeholder {operator_label}'))
})

test('saving a changed operator list says that routes follow only after apply and a restart', async () => {
  const r = routes({ 'PUT /v1/settings': (req) => ({ values: { ...settingsBody().values, ...req.body.values }, digest: 'digest-2',
    written: Object.keys(req.body.values), apply_needed: true }) })
  const { container, api } = await mount('Operators', { routes: r })
  const input = $(container, '#dsp-op-operators')
  await focus(input)
  await type(input, ALICE)
  await keydown(input, 'Enter')
  await click(button(container, 'Save'))
  assert.deepEqual(api.find('PUT', '/v1/settings')[0].body.values, { operators: [OPAL, ALICE] })
  assert.match(text(container), /✓ Saved: Operators\. Hermes’ routes and admin lists do not follow yet; see the notice at the top\./)
  assert.equal(text(document.getElementById('dsp-op-apply')), '⚠ The operator list is saved, but Hermes’ routes and admin lists ' +
    'follow it only after an operator runs hermes ctx-discord-policy apply on the host (or acts in Discord with /policy) and ' +
    'the gateway restarts. Until then Hermes routes and admits by the previous list.')
})

test('a save that needs no apply says it takes effect on the next turn and shows no apply notice', async () => {
  const r = routes({ 'PUT /v1/settings': (req) => ({ values: { ...settingsBody().values, ...req.body.values }, digest: 'digest-2',
    written: Object.keys(req.body.values), apply_needed: false }) })
  const { container } = await mount('Operators', { routes: r })
  await type($(container, '#dsp-op-label'), 'the host')
  await click(button(container, 'Save'))
  assert.match(text(container), /✓ Saved: Operator label\. Takes effect on the next turn\./)
  assert.equal(document.getElementById('dsp-op-apply'), null)
})

test('the header badge knows only snapshot and read-only', async () => {
  let { container } = await mount('Overview', { routes: routes() })
  assert.equal(text($(container, '[data-kit="badge"]')), 'ⓘ directory of 14:30 UTC')
  await cleanup()
  ;({ container } = await mount('Overview', { routes: routes({ 'GET /v1/meta': meta({ mode: 'read-only' }) }) }))
  assert.equal(text($(container, '[data-kit="badge"]')), '⚠ read-only')
  assert.doesNotMatch(text(container), /● live|gateway pid/)
})

test('no React warnings were logged', () => {
  assert.deepEqual(consoleErrors, [])
})

void GUILD2
void policy
