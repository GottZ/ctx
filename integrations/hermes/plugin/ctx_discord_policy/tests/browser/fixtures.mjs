// API bodies shaped like the settings page contract, API 2 (ctx_discord_policy 4.0); every id and name is made up.
import { NOW } from './harness.mjs'

export const BOT = '100000000000000001'
export const GUILD = '200000000000000001'
export const GUILD2 = '200000000000000002'
export const GUILD3 = '200000000000000003'
export const ALICE = '500000000000000001'
export const OPAL = '500000000000000002'
export const ROLE_MEMBERS = '400000000000000004'
export const CAT_TEXT = '300000000000000100'
export const CAT_COMMUNITY = '300000000000000200'
export const ch = (n) => '3000000000000000' + String(n).padStart(2, '0')

export const iso = (ms) => new Date(ms).toISOString()
export const secs = (ms) => ms / 1000

export const ACT = { discord: '/policy', cli: 'hermes ctx-discord-policy' }
export const HOW = 'Activate, finish, pause or deactivate this server, and choose its member role and profiles, in Discord ' +
  'with /policy or on the host with hermes ctx-discord-policy. This page never changes Hermes\' configuration.'

export function meta(extra = {}) {
  return { plugin_version: '4.1.0', api: 2, profile: 'default', mode: 'snapshot',
    features: { guidance_ops: true, member_search: true,
      rpc_methods: ['directory.guilds', 'directory.guild', 'members.search', 'users.resolve'],
      rpc_prefix: 'plugin.ctx_discord_policy.' },
    act: ACT, ...extra }
}

export function directoryChannels() {
  const c = (n, name, parent, pos, more = {}) => ({ id: ch(n), name, kind: 'text', parent_id: parent,
    parent_name: parent === CAT_TEXT ? 'Text Channels' : 'Community', position: pos, can_view: true, can_send: true, ...more })
  return [
    { id: CAT_TEXT, name: 'Text Channels', kind: 'category', parent_id: null, parent_name: null, position: 0, can_view: true, can_send: true },
    { id: CAT_COMMUNITY, name: 'Community', kind: 'category', parent_id: null, parent_name: null, position: 1, can_view: true, can_send: true },
    c(1, 'general', CAT_TEXT, 0), c(2, 'memes', CAT_TEXT, 1), c(3, 'help', CAT_TEXT, 2), c(4, 'off-topic', CAT_TEXT, 3),
    c(5, 'bot-spam', CAT_TEXT, 4), c(6, 'media', CAT_TEXT, 5),
    c(7, 'announcements', CAT_COMMUNITY, 0, { kind: 'announcement' }), c(8, 'events', CAT_COMMUNITY, 1),
    c(9, 'showcase', CAT_COMMUNITY, 2), c(10, 'mod-log', CAT_COMMUNITY, 3, { can_send: false }),
    c(11, 'questions', CAT_COMMUNITY, 4, { kind: 'forum' }), c(12, 'rules', CAT_COMMUNITY, 5, { can_view: false })
  ]
}

export function directoryRoles() {
  return [
    { id: GUILD, name: '@everyone', color: 0, position: 0, managed: false },
    { id: '400000000000000001', name: 'Moderators', color: 0, position: 3, managed: false },
    { id: '400000000000000002', name: 'Helpers', color: 0, position: 2, managed: false },
    { id: '400000000000000003', name: 'Lamplighter', color: 0, position: 1, managed: true }
  ]
}

export function directory(extra = {}) {
  return {
    source: 'snapshot', at: secs(NOW), stale: false, name: 'Example Guild', icon: null,
    label: 'directory of 2031-03-05 14:30 UTC',
    channels: directoryChannels(),
    roles: directoryRoles(),
    emojis: [{ id: '600000000000000001', name: 'lamp', animated: false, available: true }],
    ...extra
  }
}

export function noDirectory(extra = {}) {
  return { source: 'none', at: null, stale: false, name: null, icon: null, channels: [], roles: [], emojis: [],
    label: 'IDs only', ...extra }
}

export function readonlySchema() {
  return [
    { path: 'state', label: 'State', kind: 'state', help: 'Whether the policy applies in this server.' },
    { path: 'admission.member_role', label: 'Member role', kind: 'role', help: 'Members with this role are let in.' },
    { path: 'profiles.members', label: 'Members’ profile', kind: 'profile', help: 'The restricted profile members talk to.' },
    { path: 'profiles.operators', label: 'Operators’ profile', kind: 'profile', help: 'The profile operators talk to.' },
    { path: 'conversation.ambient_channels', label: 'Conversation channels', kind: 'channel_list', help: '' },
    { path: 'conversation.excluded_channels', label: 'Excluded channels', kind: 'channel_list', help: '' },
    { path: 'identity.wake_names', label: 'Names that wake it', kind: 'text_list', help: '' }
  ]
}

export function schema() {
  return {
    sections: [
      { key: 'identity', label: 'Identity', note: '', fields: [
        { path: 'identity.bot_name', label: 'Name the bot uses here', help: '', kind: 'text', max_length: 32, default: '' },
        { path: 'conversation.language', label: 'Reply language', help: '', kind: 'text', max_length: 100, default: 'the language of the message' }
      ] },
      { key: 'guidance', label: 'Guidance', note: '', fields: [
        { path: 'prompts.guild', label: 'Server guidance', help: '', kind: 'guidance', default: '' }
      ] },
      { key: 'public_lanes', label: 'Members’ lanes', note: '', fields: [
        { path: 'lanes.channel_history.enabled', label: 'Read the current channel’s history', help: '', kind: 'bool', default: true },
        { path: 'lanes.channel_history.max_limit', label: 'History limit', help: '', kind: 'int', min: 1, max: 100, default: 100 },
        { path: 'lanes.permalink_hydration', label: 'Read linked messages', help: '', kind: 'bool', default: true }
      ] },
      { key: 'operator_lane', label: 'Operator turns', note: '', fields: [
        { path: 'operator_lane.channel_hydration', label: 'Read the channel in operator turns', help: '', kind: 'bool', default: true },
        { path: 'prompts.guild_in_operator_lane', label: 'Server guidance in operator turns', help: '', kind: 'bool', default: false }
      ] },
      { key: 'managers', label: 'Management', note: '', fields: [
        { path: 'managers.mode', label: 'Who may change settings', help: '', kind: 'choice', default: 'discord_admins',
          choices: [{ value: 'discord_admins', label: 'Server admins' }, { value: 'role', label: 'Admins with a role' },
            { value: 'operators_only', label: 'Operators only' }] },
        { path: 'managers.role_ids', label: 'Roles', help: '', kind: 'role_list', max_items: 25, default: [] },
        { path: 'audit_channel', label: 'Audit channel', help: '', kind: 'channel', default: null }
      ] },
      { key: 'templates', label: 'Templates', note: '', fields: [
        { path: 'prompts.template_overrides', label: 'Template overrides', help: '', kind: 'templates', default: {} }
      ] }
    ],
    readonly: readonlySchema().filter((r) => !r.path.startsWith('profiles.')),     // 4.1.0: profiles are store-only
    store_only: readonlySchema().filter((r) => r.path.startsWith('profiles.')),
    readonly_note: 'Set by an operator in Discord (/policy) or on the host (hermes ctx-discord-policy): these change Hermes\' configuration.',
    states: ['unbound', 'pending', 'active', 'paused'], manager_modes: ['discord_admins', 'role', 'operators_only'],
    placeholders: ['bot_name', 'server_name', 'channel_name', 'channel', 'language', 'operator_label'],
    lanes: ['public', 'operator'], modes: ['ambient', 'direct'], templates: ['frame', 'ambient', 'direct'],
    limits: { guidance_hard: 20000, guidance_max: 6000 }
  }
}

export function guildSettings(extra = {}) {
  return {
    state: 'active', rev: 7, bound_by: 'dashboard', bound_at: iso(NOW - 86400000),
    identity: { bot_name: 'Lamp', wake_names: ['lamp'] },
    conversation: { ambient_channels: [ch(1), ch(2)], excluded_channels: [ch(10)], language: 'the language of the message' },
    prompts: { guild: 'Be kind.', guild_in_operator_lane: false, history: [], template_overrides: {} },
    lanes: { channel_history: { enabled: true, max_limit: 100 }, permalink_hydration: true },
    operator_lane: { channel_hydration: true },
    managers: { mode: 'discord_admins', role_ids: [] },
    audit_channel: null,
    admission: { member_role: ROLE_MEMBERS },
    profiles: { members: null, operators: null, set_by: ALICE, set_at: iso(NOW - 86400000) },
    updated_by: ALICE, updated_at: iso(NOW - 7200000),
    ...extra
  }
}

export function policy(extra = {}) {
  return {
    state: 'active', member_role: ROLE_MEMBERS, member_role_name: 'Members',
    profiles: { members: null, operators: null, general: 'members', members_effective: 'members', operators_effective: 'default' },
    member_check: { profile: 'members', ok: true, problems: [] },
    admission: { admitted: true, pending: null },
    how: HOW,
    ...extra
  }
}

export function guildDetail(extra = {}) {
  const settings = guildSettings(extra.settings || {})
  return {
    bot: BOT, guild: GUILD, name: 'Example Guild', configured: true, state: settings.state, rev: settings.rev,
    settings,
    updated: { by: ALICE, label: `Discord user ${ALICE}`, via: 'discord', at: iso(NOW - 7200000) },
    bound: { by: 'dashboard', label: 'the Hermes settings page', via: 'dashboard', at: iso(NOW - 86400000) },
    findings: [],
    guidance: { chars: settings.prompts.guild.length, max_chars: 6000,
      history: [{ sha256: 'b'.repeat(64), by: 'dashboard', label: 'the Hermes settings page', via: 'dashboard',
        at: iso(NOW - 3600000), chars: 12 }] },
    directory: { source: 'snapshot', at: secs(NOW), stale: false },
    readonly_paths: readonlySchema().map((e) => e.path),
    policy: policy({ state: settings.state, ...(extra.policy || {}) }),
    ...omitKeys(extra, ['settings', 'policy'])
  }
}

function omitKeys(obj, keys) {
  const out = { ...obj }
  for (const key of keys) delete out[key]
  return out
}

export function configuration(extra = {}) {
  return { available: true, error: null, changes: [], problems: [], notes: [], restart_needed: false, pending: {},
    admitted: [GUILD], ...extra }
}

export function overviewGuild(extra = {}) {
  return {
    id: GUILD, name: 'Example Guild', state: 'active', configured: true, rev: 7,
    updated: { by: ALICE, label: `Discord user ${ALICE}`, via: 'discord', at: iso(NOW - 7200000) },
    member_role: ROLE_MEMBERS, member_role_name: 'Members',
    profiles: { members: null, operators: null, members_effective: 'members', operators_effective: 'default' },
    member_check: { profile: 'members', ok: true, problems: [] },
    admission: { admitted: true, pending: null },
    summary: { ambient: 2, excluded: 1, guidance_chars: 1842, guidance_max: 6000, managers: 'discord_admins' },
    ...extra
  }
}

export function unboundGuild(extra = {}) {
  return {
    id: GUILD2, name: 'Second Server', state: 'unbound', configured: false, rev: 0,
    updated: { by: null, label: 'someone', via: null, at: null },
    member_role: null, member_role_name: null,
    profiles: { members: null, operators: null, members_effective: null, operators_effective: null },
    member_check: null, admission: { admitted: false, pending: null },
    summary: { ambient: 0, excluded: 0, guidance_chars: 0, guidance_max: 6000, managers: 'discord_admins' },
    ...extra
  }
}

export function overview(extra = {}) {
  return {
    profile: 'default', mode: 'snapshot',
    store: { state: 'ok', error: '', problems: [] },
    operators: { count: 1, readable: true },
    bots: [{
      id: BOT, name: 'Lamplighter', online: true,
      directory: { source: 'snapshot', at: secs(NOW), stale: false },
      general_profile: 'members',
      general_check: { profile: 'members', ok: true, problems: [] },
      configuration: configuration(),
      guilds: [overviewGuild(), unboundGuild()]
    }],
    next_step: null,
    act: ACT,
    ...extra
  }
}

export function settingsBody(extra = {}) {
  return {
    values: { operators: [OPAL], member_profile_keys: [], frame_prompt: '', operator_label: 'the operator',
      guild_prompt_max_chars: 6000, notify_operators: true, member_search: true },
    digest: 'digest-1', readable: true, error: null, ineffective: { member_profile_keys: [] },
    keys: [
      { key: 'operators', label: 'Operators', help: '', kind: 'list' },
      { key: 'member_profile_keys', label: 'Additional settings a member profile may carry',
        help: 'Key paths and env:<NAME> the plugin’s list does not classify.', kind: 'key_list' },
      { key: 'frame_prompt', label: 'Operator frame', help: '', kind: 'str' },
      { key: 'operator_label', label: 'Operator label', help: '', kind: 'str' },
      { key: 'guild_prompt_max_chars', label: 'Guidance limit', help: '', kind: 'int' },
      { key: 'notify_operators', label: 'Direct-message operators', help: '', kind: 'bool' },
      { key: 'member_search', label: 'Member search', help: '', kind: 'bool' }
    ],
    ...extra
  }
}

export function previewBody(draft = '', extra = {}) {
  const guidance = draft ? `> ${draft}` : ''
  return {
    text: `frame\n\ncapability\n\nconversation\n\n${guidance}`,
    sections: [
      { kind: 'frame', title: 'Operator frame', text: 'You are the operator’s assistant.' },
      { kind: 'capability', title: '[Capability lane: public]', text: 'Members may read this channel.' },
      { kind: 'conversation', title: '[Conversation lane: ambient]', text: 'Join in when it helps.' },
      { kind: 'guidance', title: 'Server guidance', text: guidance }
    ],
    length: 6000 + guidance.length, budget: 9500, over_budget: false, guidance: draft ? 'included' : 'empty',
    guidance_chars: draft.length, guidance_chars_used: guidance.length, truncated_by: [],
    placeholders: { server_name: 'Example Guild' }, unknown_placeholders: /\{botname\}/.test(draft) ? ['botname'] : [], warnings: [],
    check: { chars: draft.length, max_chars: 6000, needed: guidance.length + 2, room: 3410, fits: true, problems: [],
      unknown_placeholders: /\{botname\}/.test(draft) ? ['botname'] : [] },
    capability_source: 'runtime',
    ...extra
  }
}

// GET /v1/profiles: the profiles that can be chosen for members, the others with their first finding, every profile.
export function profileChoices(extra = {}) {
  return {
    eligible: [{ name: 'fresh', ready: false }, { name: 'members', ready: true }, { name: 'members2', ready: true }],
    others: [{ name: 'wide', first: 'memory.provider is \'honcho\': an external memory provider reaches members’ turns', count: 2 }],
    profiles: ['default', 'fresh', 'members', 'members2', 'wide'],
    ...extra
  }
}

// GET /v1/member-profile-keys: what the operator may additionally allow member profiles to carry.
export function keySuggestions(extra = {}) {
  return {
    hermes: true, note: null,
    suggestions: [
      { key: 'curator', kind: 'path', why: 'a background fork over the profile’s skills', carried_by: ['members'] },
      { key: 'env:MY_PROVIDER_REGION', kind: 'env', why: '', carried_by: ['members'] },
      { key: 'display.runtime_footer', kind: 'path', why: 'the footer field cwd shows a host path', carried_by: [] },
      { key: 'gateway.bot_loop_guard', kind: 'path', why: '', carried_by: [] }
    ],
    ...extra
  }
}

// The usual route table for a configured, active server; pass overrides per test.
export function routes(over = {}) {
  return {
    'GET /v1/meta': meta(),
    'GET /v1/overview': overview(),
    'GET /v1/schema': schema(),
    [`GET /v1/guilds/${BOT}/${GUILD}`]: guildDetail(),
    [`GET /v1/directory/${BOT}/${GUILD}`]: directory(),
    [`GET /v1/users/${BOT}`]: { users: { [ALICE]: { name: 'alice', display_name: 'alice' }, [OPAL]: { name: 'opal', display_name: 'Opal' } } },
    'GET /v1/audit': { entries: [], guidance: [] },
    'POST /v1/preview': (req) => previewBody(req.body.draft || ''),
    'GET /v1/settings': settingsBody(),
    'GET /v1/member-profile-keys': keySuggestions(),
    'GET /v1/profiles': profileChoices(),
    ...over
  }
}

// A fake of the gateway's read-only plugin RPC (deps.rpc): answers per method, records every call.
// handlers: {'members.search': (params) => result | Error}; a method without a handler answers null.
export function fakeRpc(handlers = {}) {
  const calls = []
  const rpc = async (method, params) => {
    calls.push({ method, params: JSON.parse(JSON.stringify(params)) })
    const handler = handlers[method]
    const out = typeof handler === 'function' ? await handler(params) : (handler === undefined ? null : handler)
    if (out instanceof Error) throw out
    return out === null ? null : JSON.parse(JSON.stringify(out))
  }
  return { rpc, calls, find: (method) => calls.filter((c) => c.method === method) }
}
