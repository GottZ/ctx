// Pins the block-workbench filter model (plan §W2): defaultFilters is empty,
// toSearchParams mirrors active facets (category single, tags array) and OMITS
// defaults, and NEVER emits a scope/sensitivity request field (the /api/search
// contract has neither — scope is a client-side facet only). Mirrors
// lib/graph/filters.test.ts.

import { describe, expect, it } from 'vitest'
import {
  blockFiltersToQuery,
  defaultFilters,
  hasServerFacet,
  includeTypes,
  isDefault,
  parseBlockFilters,
  scopeVisible,
  toSearchParams,
  type BlockFilters,
} from './filters'

describe('defaultFilters / isDefault', () => {
  it('default is empty across every field', () => {
    const f = defaultFilters()
    expect(f).toEqual({ query: '', category: '', tags: [], types: [], scope: '' })
    expect(isDefault(f)).toBe(true)
  })

  it('any active facet makes it non-default', () => {
    expect(isDefault({ ...defaultFilters(), query: 'go' })).toBe(false)
    expect(isDefault({ ...defaultFilters(), category: 'learnings' })).toBe(false)
    expect(isDefault({ ...defaultFilters(), tags: ['a'] })).toBe(false)
    expect(isDefault({ ...defaultFilters(), types: ['checkpoint'] })).toBe(false)
    expect(isDefault({ ...defaultFilters(), scope: 'private' })).toBe(false)
  })
})

describe('toSearchParams', () => {
  it('on defaults sends only an empty query (server defaults stay authoritative)', () => {
    expect(toSearchParams(defaultFilters())).toEqual({ query: '' })
  })

  it('mirrors active query + category + tags', () => {
    const body = toSearchParams({ query: 'graph', category: 'learnings', tags: ['a', 'b'], types: [], scope: '' })
    expect(body).toEqual({ query: 'graph', category: 'learnings', tags: ['a', 'b'] })
  })

  it('omits an empty category and empty tags', () => {
    expect(toSearchParams({ ...defaultFilters(), query: 'x' })).toEqual({ query: 'x' })
    // empty category string and empty tag array must NOT appear as keys
    const body = toSearchParams({ query: '', category: '', tags: [], types: [], scope: '' })
    expect('category' in body).toBe(false)
    expect('tags' in body).toBe(false)
    // an empty types array is no filter: the key stays out of the body
    expect('types' in body).toBe(false)
  })

  it('NEVER emits a scope or sensitivity request field (client-side facet only)', () => {
    const body = toSearchParams({ query: 'x', category: 'learnings', tags: ['a'], types: ['issue'], scope: 'private' })
    expect('scope' in body).toBe(false)
    expect('sensitivity' in body).toBe(false)
  })

  it('clones the tags array (no shared reference into the body)', () => {
    const f = { ...defaultFilters(), tags: ['a'] }
    const body = toSearchParams(f)
    expect(body.tags).toEqual(['a'])
    expect(body.tags).not.toBe(f.tags)
  })

  // #342: with search.leave_out_never_ranked on, only a search that names the
  // type finds a checkpoint by text.
  it('names the selected types, cloned', () => {
    const f = { ...defaultFilters(), query: 'head', types: ['checkpoint', 'insight'] }
    const body = toSearchParams(f)
    expect(body).toEqual({ query: 'head', types: ['checkpoint', 'insight'] })
    expect(body.types).not.toBe(f.types)
  })
})

describe('scopeVisible (client-side scope facet)', () => {
  it('passes every result when scope is empty', () => {
    expect(scopeVisible({ scope: 'private' }, defaultFilters())).toBe(true)
    expect(scopeVisible({ scope: 'shared' }, defaultFilters())).toBe(true)
  })

  it('narrows to the selected scope', () => {
    const f = { ...defaultFilters(), scope: 'private' }
    expect(scopeVisible({ scope: 'private' }, f)).toBe(true)
    expect(scopeVisible({ scope: 'shared' }, f)).toBe(false)
  })
})

describe('hasServerFacet', () => {
  it('is true for each facet the server filters by, not for the text or the scope chip', () => {
    expect(hasServerFacet({ ...defaultFilters(), category: 'learnings' })).toBe(true)
    expect(hasServerFacet({ ...defaultFilters(), tags: ['a'] })).toBe(true)
    expect(hasServerFacet({ ...defaultFilters(), types: ['issue'] })).toBe(true)
    expect(hasServerFacet({ ...defaultFilters(), query: 'x', scope: 'private' })).toBe(false)
  })
})

describe('includeTypes', () => {
  it('selects every known type plus the ones the server named, sorted, each once', () => {
    const f = { ...defaultFilters(), query: 'head' }
    expect(includeTypes(f, ['knowledge', 'checkpoint'], ['insight', 'checkpoint'])).toEqual({
      ...f,
      types: ['checkpoint', 'insight', 'knowledge'],
    })
  })

  it('works without a registry list: the names of the answer are enough', () => {
    expect(includeTypes(defaultFilters(), [], ['checkpoint']).types).toEqual(['checkpoint'])
  })
})

describe('URL state', () => {
  const FULL: BlockFilters = {
    query: 'chain head & more',
    category: 'compaction-checkpoints',
    tags: ['a b', 'c'],
    types: ['checkpoint', 'system-meta'],
    scope: '',
  }

  it('the empty state has no query string', () => {
    expect(blockFiltersToQuery(defaultFilters())).toBe('')
    expect(parseBlockFilters('')).toEqual(defaultFilters())
  })

  it('round-trips every facet', () => {
    expect(parseBlockFilters(blockFiltersToQuery(FULL))).toEqual(FULL)
  })

  it('round-trips each facet alone (a dropped param cannot hide behind the others)', () => {
    for (const key of ['query', 'category', 'tags', 'types'] as const) {
      const f: BlockFilters = { ...defaultFilters(), [key]: FULL[key] }
      expect(blockFiltersToQuery(f), key).not.toBe('')
      expect(parseBlockFilters(blockFiltersToQuery(f)), key).toEqual(f)
    }
  })

  it('writes one stable form: fixed key order, one key per tag and type', () => {
    expect(blockFiltersToQuery({ ...FULL, query: 'q', tags: ['x', 'y'], category: 'c' })).toBe(
      '?q=q&category=c&tag=x&tag=y&type=checkpoint&type=system-meta',
    )
  })

  // The chip narrows the rows that are loaded. In a link it would hide every
  // row of the first page as soon as newer blocks of other scopes fill it.
  it('leaves the scope chip out', () => {
    expect(blockFiltersToQuery({ ...defaultFilters(), scope: 'private' })).toBe('')
    expect(parseBlockFilters('?scope=private')).toEqual(defaultFilters())
  })

  it('reads a hand-written link: comma lists, blanks and repeats', () => {
    expect(parseBlockFilters('?q=%20head%20&type=checkpoint,insight&type=checkpoint&type=&tag=a,,b')).toEqual({
      ...defaultFilters(),
      query: 'head',
      types: ['checkpoint', 'insight'],
      tags: ['a', 'b'],
    })
  })
})
