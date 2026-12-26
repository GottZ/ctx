// The composer's status line (issue #750, the owner's decision of
// 2026-12-21): token use and speed of the last turn, always, and a warning
// when the open chat sends stored tool results below today's floor of their
// scopes. No dialog, no block: sending stays possible, and a warning the user
// sent past stays, muted, while it is unchanged.

import type { ChatStore } from './store.svelte'
import type { ChatMessage, FloorCheck, StagedWriteInfo } from './types'

/** One model call of a turn: a usage event, or a stored answer. */
export interface Call {
  prompt_tokens?: number
  completion_tokens?: number
  duration_ms?: number
  window?: unknown
}

/** The model calls of the last answered turn of a stored history. */
export function lastTurn(messages: ChatMessage[]): Call[] {
  const out: Call[] = []
  for (let i = messages.length - 1; i >= 0; i--) {
    const m = messages[i]
    if (m.role === 'user' && out.length > 0) break
    if (m.role === 'assistant' && m.completion_tokens != null) out.unshift({ ...m, window: m.metadata?.window })
  }
  return out
}

/**
 * "Context 1200 / 8192 tok · answer 300 tok · 41.5 tok/s": the prompt of the
 * turn's last call (what the conversation fills of the row's window), the
 * answer tokens of all its calls, and those per second of their wire time
 * (prefill included). null before the first answer, and when the backend
 * reported no tokens (a stored count of 0).
 */
export function usageText(calls: Call[]): string | null {
  let answer = 0
  let ms = 0
  for (const c of calls) {
    answer += c.completion_tokens ?? 0
    ms += c.duration_ms ?? 0
  }
  const last = calls.at(-1)
  if (!last?.prompt_tokens && !answer) return null
  const win = typeof last?.window === 'number' ? ` / ${last.window}` : ''
  const tps = answer && ms ? ` · ${((answer * 1000) / ms).toFixed(1)} tok/s` : ''
  return `Context ${last?.prompt_tokens ?? 0}${win} tok · answer ${answer} tok${tps}`
}

/** The warning of a floor check, in one sentence; null when it is ok. */
export function floorText(f: FloorCheck | null): string | null {
  if (!f || f.state === 'ok') return null
  if (f.state === 'unreadable')
    return 'Sensitivity floors unreadable: this chat goes only to backends that take credentials.'
  const one = f.results === 1
  return `${f.results} earlier tool result${one ? '' : 's'} from ${f.scopes?.join(', ')} ${one ? 'is' : 'are'} below today's floor (${f.floor}); this chat sends ${one ? 'it' : 'them'} at ${f.route}.`
}

// The higher of two levels. Not blocks/edit's sensitivityRank: importing it cuts
// that module out of its page as a chunk of its own, for these four words.
const LEVELS = ['public', 'internal', 'personal', 'credentials']
const higher = (a: string, b: string): string => (LEVELS.indexOf(b) > LEVELS.indexOf(a) ? b : a)

/**
 * The level of a conversation, as the server keeps it: the highest of its
 * stored messages, and what the results of the turn in view raised it to.
 */
export function conversationLevel(s: Pick<ChatStore, 'messages' | 'liveTools'>): string {
  const stored = s.messages.reduce((level, m) => (m.seq > 0 ? higher(level, m.sensitivity) : level), 'public')
  return s.liveTools.reduce((level, t) => higher(level, t.result?.max_sensitivity ?? ''), stored)
}

/**
 * The level the confirm of a card stores its block at, and the level it would
 * have without the conversation, '' when that raised nothing. The confirm reads
 * the conversation's level again, so one that rose since the stage counts.
 * Both are '' for a card that names no level (an update of an older release).
 */
export function cardLevel(staged: StagedWriteInfo, conversation: string): { level: string; without: string } {
  if (!staged.sensitivity) return { level: '', without: '' }
  const own = staged.sensitivity_without || staged.sensitivity
  const level = higher(staged.sensitivity, conversation)
  return { level, without: level === own ? '' : own }
}

/** What makes a warning the same one: the session and the check's facts. */
export function floorKey(id: string | null, f: FloorCheck | null): string {
  return JSON.stringify([id, f])
}

/** The status line of store s: the live turn's usage, else the last stored one. */
export function statusLine(s: ChatStore): { usage: string | null; warning: string | null; sent: boolean } {
  const calls = s.liveUsage.length > 0 ? s.liveUsage : lastTurn(s.messages)
  return { usage: usageText(calls), warning: floorText(s.floor), sent: s.floorSent === floorKey(s.currentId, s.floor) }
}
