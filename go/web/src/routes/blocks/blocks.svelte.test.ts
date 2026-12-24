// BlocksModel gates (block-workbench W1, read-only): load() reaches 'ready'
// and fills results from the empty-query default list (newest-first); the api
// is called WITHOUT a query text (or an empty one). search(q) forwards q to
// the search api. An ApiError lands in status 'error' + loadError. fakeApi
// tracks calls (pool.svelte.test.ts pattern). No W2-filter / W4-editor cases.

import { describe, expect, it } from 'vitest'
import { ApiError } from '../../lib/api'
import type {
  BlocksApi,
  ListCategoriesResponse,
  ListMetaResponse,
  SearchCursor,
  SearchRequest,
} from '../../lib/api/blocks'
import type { TypesListResponse } from '../../lib/api/types'
import type { BlockDetail, SearchResponse, SearchResult } from '../../lib/graph/api'
import { defaultFilters } from '../../lib/blocks/filters'
import { BlocksModel } from './blocks.svelte'

function result(p: Partial<SearchResult> & Pick<SearchResult, 'id'>): SearchResult {
  return {
    category: 'learnings',
    tags: [],
    title: `title-${p.id}`,
    content_preview: 'preview',
    content_length: 7,
    scope: 'private',
    updated_at: '2026-06-14T00:00:00Z',
    created_at: '2026-06-01T00:00:00Z',
    ...p,
  }
}

/** GET /api/types reduced to what the model reads: the names. */
function typesList(...names: string[]): TypesListResponse {
  return { success: true, types: names.map((name) => ({ name })) } as unknown as TypesListResponse
}

interface Call {
  m: 'search' | 'listMeta' | 'listCategories' | 'listTypes' | 'get'
  query?: string
  category?: string
  tags?: string[]
  types?: string[]
  id?: string
}

function fakeApi(initial: SearchResult[], fail?: Partial<Record<Call['m'], ApiError>>): BlocksApi & {
  calls: Call[]
  setResults: (r: SearchResult[]) => void
} {
  const calls: Call[] = []
  let current = initial
  return {
    calls,
    setResults: (r: SearchResult[]) => (current = r),
    search: (req): Promise<SearchResponse> => {
      calls.push({ m: 'search', query: req.query, category: req.category, tags: req.tags, types: req.types })
      if (fail?.search) return Promise.reject(fail.search)
      return Promise.resolve({ count: current.length, results: current })
    },
    listMeta: (): Promise<ListMetaResponse> => {
      calls.push({ m: 'listMeta' })
      if (fail?.listMeta) return Promise.reject(fail.listMeta)
      return Promise.resolve({ success: true, blocks: [] })
    },
    listCategories: (): Promise<ListCategoriesResponse> => {
      calls.push({ m: 'listCategories' })
      if (fail?.listCategories) return Promise.reject(fail.listCategories)
      return Promise.resolve({
        success: true,
        categories: [
          { category: 'learnings', count: 3 },
          { category: 'decisions', count: 2 },
        ],
      })
    },
    listTypes: (): Promise<TypesListResponse> => {
      calls.push({ m: 'listTypes' })
      if (fail?.listTypes) return Promise.reject(fail.listTypes)
      return Promise.resolve(typesList('knowledge', 'checkpoint'))
    },
    get: (id: string): Promise<{ success: true; block: BlockDetail }> => {
      calls.push({ m: 'get', id })
      if (fail?.get) return Promise.reject(fail.get)
      return Promise.resolve({
        success: true,
        block: {
          id,
          category: 'learnings',
          tags: [],
          title: 't',
          content: 'c',
          metadata: null,
          scope: 'private',
          created_at: '2026-06-01T00:00:00Z',
          updated_at: '2026-06-14T00:00:00Z',
        },
      })
    },
  }
}

describe('BlocksModel load', () => {
  it('populates and reaches ready', async () => {
    const api = fakeApi([result({ id: 'b1' }), result({ id: 'b2' })])
    const m = new BlocksModel(api)
    await m.load()
    expect(m.status).toBe('ready')
    expect(m.results).toHaveLength(2)
    expect(m.results[0]?.id).toBe('b1')
  })

  it('loads the default list with no query text', async () => {
    const api = fakeApi([result({ id: 'b1' })])
    const m = new BlocksModel(api)
    await m.load()
    const search = api.calls.find((c) => c.m === 'search')
    expect(search).toBeDefined()
    // Empty-query default list: the model must not invent a query string
    // (no `?? ''` coalesce — an undefined query must fail this, not pass).
    expect(search?.query).toBe('')
  })

  it('surfaces a load error', async () => {
    const api = fakeApi([], { search: new ApiError(403, 'forbidden', 'no access') })
    const m = new BlocksModel(api)
    await m.load()
    expect(m.status).toBe('error')
    expect(m.loadError?.status).toBe(403)
  })
})

describe('BlocksModel search', () => {
  it('forwards the query to the api and reaches ready', async () => {
    const api = fakeApi([result({ id: 'b1' })])
    const m = new BlocksModel(api)
    await m.search('graph traversal')
    const search = api.calls.find((c) => c.m === 'search')
    expect(search?.query).toBe('graph traversal')
    expect(m.status).toBe('ready')
    expect(m.results).toHaveLength(1)
  })

  it('surfaces a search error', async () => {
    const api = fakeApi([], { search: new ApiError(500, 'server', 'boom') })
    const m = new BlocksModel(api)
    await m.search('q')
    expect(m.status).toBe('error')
    expect(m.loadError?.status).toBe(500)
  })
})

describe('BlocksModel filters (W2)', () => {
  it('forwards active category + tags into the search body', async () => {
    const api = fakeApi([result({ id: 'b1' })])
    const m = new BlocksModel(api)
    await m.setFilters({ ...defaultFilters(), query: 'go', category: 'learnings', tags: ['a', 'b'] })
    const search = api.calls.find((c) => c.m === 'search')
    expect(search?.query).toBe('go')
    expect(search?.category).toBe('learnings')
    expect(search?.tags).toEqual(['a', 'b'])
    expect(m.status).toBe('ready')
    expect(m.filters.category).toBe('learnings')
  })

  it('empty filters behave like W1 (empty query, no category/tags)', async () => {
    const api = fakeApi([result({ id: 'b1' })])
    const m = new BlocksModel(api)
    await m.setFilters(defaultFilters())
    const search = api.calls.find((c) => c.m === 'search')
    expect(search?.query).toBe('')
    // Defaults are omitted from the body — undefined, not '' / [].
    expect(search?.category).toBeUndefined()
    expect(search?.tags).toBeUndefined()
  })

  it('loadCategories fills the facet options', async () => {
    const api = fakeApi([])
    const m = new BlocksModel(api)
    await m.loadCategories()
    expect(api.calls.some((c) => c.m === 'listCategories')).toBe(true)
    expect(m.categories.map((c) => c.category)).toEqual(['learnings', 'decisions'])
  })
})

describe('BlocksModel loadMore (W7)', () => {
  // A fake that serves a SCRIPTED sequence of search responses (page 1, page 2,
  // …) and records the `after` cursor of every search call, so the test can
  // prove the cursor round-trips and the pages append without duplication.
  function paginatingApi(pages: SearchResponse[]): BlocksApi & { afters: (SearchCursor | undefined)[] } {
    const afters: (SearchCursor | undefined)[] = []
    let i = 0
    return {
      afters,
      search: (req: SearchRequest): Promise<SearchResponse> => {
        afters.push(req.after)
        const page = pages[Math.min(i, pages.length - 1)]
        i += 1
        return Promise.resolve(page)
      },
      listMeta: (): Promise<ListMetaResponse> => Promise.resolve({ success: true, blocks: [] }),
      listCategories: (): Promise<ListCategoriesResponse> =>
        Promise.resolve({ success: true, categories: [] }),
      listTypes: (): Promise<TypesListResponse> => Promise.resolve(typesList()),
      get: (id: string): Promise<{ success: true; block: BlockDetail }> =>
        Promise.resolve({
          success: true,
          block: {
            id,
            category: 'learnings',
            tags: [],
            title: 't',
            content: 'c',
            metadata: null,
            scope: 'private',
            created_at: '2026-06-01T00:00:00Z',
            updated_at: '2026-06-14T00:00:00Z',
          },
        }),
    }
  }

  const cursor1: SearchCursor = { after_updated: '2026-06-14T10:00:00Z', after_id: 'b2' }

  it('appends the next page, adopts the next cursor, then stops at null', async () => {
    const api = paginatingApi([
      // page 1: full window, more to come → next_after set
      { count: 2, results: [result({ id: 'b1' }), result({ id: 'b2' })], next_after: cursor1 },
      // page 2: last page → next_after null
      { count: 1, results: [result({ id: 'b3' })], next_after: null },
    ])
    const m = new BlocksModel(api)

    await m.load()
    expect(m.results.map((r) => r.id)).toEqual(['b1', 'b2'])
    // page 1 produced a cursor → loadMore is available.
    expect(m.nextCursor).toEqual(cursor1)

    await m.loadMore()
    // APPEND, not replace — page 2 is concatenated onto page 1.
    expect(m.results.map((r) => r.id)).toEqual(['b1', 'b2', 'b3'])
    // The cursor from page 1 was sent up on the loadMore call.
    expect(api.afters[1]).toEqual(cursor1)
    // page 2 was the last page → cursor cleared, loadMore now inert.
    expect(m.nextCursor).toBeNull()

    const callsBefore = api.afters.length
    await m.loadMore()
    expect(api.afters.length).toBe(callsBefore) // no further search call
    expect(m.results).toHaveLength(3) // unchanged
  })

  it('newest-first load with no further pages leaves nextCursor null', async () => {
    const api = paginatingApi([{ count: 1, results: [result({ id: 'b1' })], next_after: null }])
    const m = new BlocksModel(api)
    await m.load()
    expect(m.nextCursor).toBeNull()
    const before = api.afters.length
    await m.loadMore() // inert
    expect(api.afters.length).toBe(before)
  })
})

describe('BlocksModel types (#342)', () => {
  /** search() settles when the test says so — for answers that overtake each other. */
  function manualApi(): BlocksApi & {
    sent: SearchRequest[]
    signals: (AbortSignal | undefined)[]
    answer: (i: number, r: SearchResponse | ApiError) => Promise<void>
  } {
    const sent: SearchRequest[] = []
    const signals: (AbortSignal | undefined)[] = []
    const settle: ((r: SearchResponse | ApiError) => void)[] = []
    return {
      ...fakeApi([]),
      sent,
      signals,
      search: (req, signal) => {
        sent.push(req)
        signals.push(signal)
        return new Promise((resolve, reject) =>
          settle.push((r) => (r instanceof ApiError ? reject(r) : resolve(r))),
        )
      },
      answer: async (i, r) => {
        settle[i](r)
        await new Promise((resolve) => setTimeout(resolve, 0))
      },
    }
  }

  it('sends the selected types, and none when nothing is selected', async () => {
    const api = fakeApi([result({ id: 'b1' })])
    const m = new BlocksModel(api)
    await m.setFilters({ ...defaultFilters(), query: 'head', types: ['checkpoint'] })
    await m.setFilters({ ...defaultFilters(), query: 'head' })
    expect(api.calls.map((c) => c.types)).toEqual([['checkpoint'], undefined])
  })

  it('loads the first page from the filters it is given', async () => {
    const api = fakeApi([])
    const m = new BlocksModel(api)
    await m.load({ ...defaultFilters(), query: 'head', types: ['checkpoint'] })
    expect(api.calls[0]).toMatchObject({ m: 'search', query: 'head', types: ['checkpoint'] })
    expect(m.filters.types).toEqual(['checkpoint'])
    expect(m.query).toBe('head')
  })

  it('loadTypes offers the registry names sorted; a failed read leaves none', async () => {
    const m = new BlocksModel(fakeApi([]))
    await m.loadTypes()
    expect(m.types).toEqual(['checkpoint', 'knowledge'])
    const down = new BlocksModel(fakeApi([], { listTypes: new ApiError(500, 'server', 'boom') }))
    await down.loadTypes()
    expect(down.types).toEqual([])
    expect(down.status).toBe('idle')
  })

  it('keeps the types the answer left out, and drops them with the next answer', async () => {
    const api = manualApi()
    const m = new BlocksModel(api)
    void m.setFilters({ ...defaultFilters(), query: 'head' })
    await api.answer(0, { count: 0, results: [], filters: { types_exclude: ['checkpoint', 'insight'] } })
    expect(m.leftOut).toEqual(['checkpoint', 'insight'])
    void m.setFilters({ ...defaultFilters(), query: 'head', types: ['checkpoint'] })
    await api.answer(1, { count: 0, results: [], filters: { types_exclude: null } })
    expect(m.leftOut).toEqual([])
  })

  // The popover stays open across toggles, so searches overlap: the slow
  // answer to an earlier selection must not replace the one to the last.
  it('an overtaken answer does not replace the newer list', async () => {
    const api = manualApi()
    const m = new BlocksModel(api)
    void m.setFilters({ ...defaultFilters(), query: 'head', types: ['checkpoint'] })
    void m.setFilters({ ...defaultFilters(), query: 'head', types: ['checkpoint', 'insight'] })
    await api.answer(1, { count: 1, results: [result({ id: 'new' })] })
    await api.answer(0, { count: 1, results: [result({ id: 'old' })] })
    expect(m.results.map((r) => r.id)).toEqual(['new'])
    expect(m.status).toBe('ready')
  })

  it('aborts the overtaken search, and its failure does not replace the newer list', async () => {
    const api = manualApi()
    const m = new BlocksModel(api)
    void m.setFilters({ ...defaultFilters(), query: 'head', types: ['checkpoint'] })
    void m.setFilters({ ...defaultFilters(), query: 'head' })
    expect(api.signals.map((s) => s?.aborted)).toEqual([true, false])
    await api.answer(1, { count: 1, results: [result({ id: 'new' })] })
    await api.answer(0, new ApiError(0, 'network', 'aborted'))
    expect(m.results.map((r) => r.id)).toEqual(['new'])
    expect(m.status).toBe('ready')
    expect(m.loadError).toBeNull()
  })

  it('a page asked for before a filter change is not appended to the new list', async () => {
    const api = manualApi()
    const m = new BlocksModel(api)
    const after: SearchCursor = { after_updated: '2026-06-14T10:00:00Z', after_id: 'b1' }
    void m.setFilters({ ...defaultFilters(), types: ['checkpoint'] })
    await api.answer(0, { count: 1, results: [result({ id: 'b1' })], next_after: after })
    void m.loadMore()
    expect(api.sent[1]).toEqual({ query: '', types: ['checkpoint'], after })
    void m.setFilters({ ...defaultFilters(), types: ['insight'] })
    await api.answer(2, { count: 1, results: [result({ id: 'i1' })], next_after: { ...after, after_id: 'i1' } })
    await api.answer(1, { count: 1, results: [result({ id: 'b2' })], next_after: null })
    expect(m.results.map((r) => r.id)).toEqual(['i1'])
    expect(m.nextCursor?.after_id).toBe('i1')
    expect(m.loadingMore).toBe(false)
  })

  it('a page that fails after a filter change leaves the new list and its own append alone', async () => {
    const api = manualApi()
    const m = new BlocksModel(api)
    const after: SearchCursor = { after_updated: '2026-06-14T10:00:00Z', after_id: 'b1' }
    void m.setFilters({ ...defaultFilters(), types: ['checkpoint'] })
    await api.answer(0, { count: 1, results: [result({ id: 'b1' })], next_after: after })
    void m.loadMore()
    void m.setFilters({ ...defaultFilters(), types: ['insight'] })
    expect(m.loadingMore).toBe(false)
    expect(api.signals[1]?.aborted).toBe(true)
    await api.answer(2, { count: 1, results: [result({ id: 'i1' })], next_after: after })
    void m.loadMore()
    await api.answer(1, new ApiError(0, 'network', 'aborted'))
    expect(m.loadError).toBeNull()
    expect(m.loadingMore).toBe(true)
    await api.answer(3, { count: 1, results: [result({ id: 'i2' })], next_after: null })
    expect(m.results.map((r) => r.id)).toEqual(['i1', 'i2'])
    expect(m.loadingMore).toBe(false)
  })
})
