// Block-workbench filter model (W2, plan §W2): category + tags + types + free-text
// query as ONE reducer state -> POST /api/search params. Pure module, pinned
// by filters.test.ts (mirrors lib/graph/filters.ts).
//
// SCOPE DECISION: POST /api/search has NO scope param — the server gates
// visibility through the auth key's readScopes (context_search.go:25). A scope
// facet is therefore CLIENT-SIDE only: `scope` lives in the filter state and
// the page narrows the already-loaded results to it (scopeVisible), but
// toSearchParams MUST NEVER emit a scope (or sensitivity) request field — those
// are not part of the /api/search contract.
//
// `category` is single-select (server WHERE category = $n); `tags` is a
// free-text array (server WHERE tags && $n, overlap match); `query` is the
// stemmed FTS text (empty -> newest-first default list).
//
// `types` names block types (server WHERE type_name = ANY($n), #342). Empty is
// NOT "every type": it leaves the choice to the server, and a text search then
// leaves the never-ranked types out when search.leave_out_never_ranked is on.
//
// What the server filters by travels in the URL (?q=&category=&tag=&type=), as
// on /issues: a filtered list survives a reload and can be linked to. The scope
// chip stays out: it narrows the loaded rows only, so a link with it would show
// nothing once newer blocks of other scopes fill the first page.

import type { SearchRequest } from '../api/blocks'
import type { SearchResult } from '../graph/api'

export interface BlockFilters {
  /** Stemmed FTS text; '' = newest-first default list. */
  query: string
  /** Single category (server matches `category = $n`); '' = all. */
  category: string
  /** Free-text tag array (server overlap-matches `tags && $n`); [] = all. */
  tags: string[]
  /** Named block types; [] = none named, the server decides (see above). */
  types: string[]
  /** CLIENT-SIDE only scope chip over the visible results; '' = all scopes. */
  scope: string
}

export function defaultFilters(): BlockFilters {
  return { query: '', category: '', tags: [], types: [], scope: '' }
}

export function isDefault(f: BlockFilters): boolean {
  return f.query === '' && !hasServerFacet(f) && f.scope === ''
}

/** True when a facet besides the text narrows what the server returns. */
export function hasServerFacet(f: BlockFilters): boolean {
  return f.category !== '' || f.tags.length > 0 || f.types.length > 0
}

/**
 * The same search over every type of the caller's registry: its names plus the
 * ones the last answer left out (the registry list may have failed to load).
 */
export function includeTypes(f: BlockFilters, known: string[], leftOut: string[]): BlockFilters {
  return { ...f, types: [...new Set([...known, ...leftOut])].sort() }
}

/** Values of a repeated key; a hand-written link may use a comma list instead. */
function listParam(sp: URLSearchParams, key: string): string[] {
  const values = sp.getAll(key).flatMap((v) => v.split(','))
  return [...new Set(values.map((v) => v.trim()).filter((v) => v !== ''))]
}

/** The filter state of a `location.search` string, without scope. Never throws. */
export function parseBlockFilters(search: string): BlockFilters {
  const sp = new URLSearchParams(search)
  const one = (key: string): string => sp.get(key)?.trim() ?? ''
  return {
    query: one('q'),
    category: one('category'),
    tags: listParam(sp, 'tag'),
    types: listParam(sp, 'type'),
    scope: '',
  }
}

/** Back to a `location.search` string: fixed key order, '' for the defaults. */
export function blockFiltersToQuery(f: BlockFilters): string {
  const sp = new URLSearchParams()
  if (f.query !== '') sp.set('q', f.query)
  if (f.category !== '') sp.set('category', f.category)
  for (const t of f.tags) sp.append('tag', t)
  for (const t of f.types) sp.append('type', t)
  const s = sp.toString()
  return s === '' ? '' : `?${s}`
}

/**
 * Server-side search params for POST /api/search. The query is ALWAYS sent;
 * category/tags/types only when active (empty category string and empty arrays
 * are omitted so the server applies its own defaults). Never emits scope or
 * sensitivity — neither is a /api/search field (scope is a client-side facet,
 * sensitivity is not exposed at all). Mirrors the toEgoQuery omit pattern.
 */
export function toSearchParams(f: BlockFilters): SearchRequest {
  const body: SearchRequest = { query: f.query }
  if (f.category !== '') body.category = f.category
  if (f.tags.length > 0) body.tags = [...f.tags]
  if (f.types.length > 0) body.types = [...f.types]
  return body
}

/**
 * CLIENT-SIDE scope predicate over an already-loaded result: an empty scope
 * filter passes all, otherwise the result's scope must match exactly. The
 * server gates true visibility through the auth key's readScopes — this only
 * narrows what is already visible.
 */
export function scopeVisible(r: Pick<SearchResult, 'scope'>, f: BlockFilters): boolean {
  return f.scope === '' || r.scope === f.scope
}
