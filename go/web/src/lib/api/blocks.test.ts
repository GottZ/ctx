// blocks.ts wrapper gates (block-workbench W1): searchBlocks builds the
// POST /api/search body verbatim (query/category/tags/compact/limit) and
// mirrors the server's MAX-50 limit clamp client-side; listMeta calls the
// scope-gated manage list-meta action. Pure node, fetch stubbed — mirrors
// lib/api.test.ts. No secret-shaped literals.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { configureApi } from '../api'
import { MAX_SEARCH_LIMIT, deleteBlock, listCategories, listMeta, searchBlocks, storeBlock, updateBlock } from './blocks'

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

function stubFetch(...responses: Response[]): ReturnType<typeof vi.fn> {
  const mock = vi.fn()
  for (const res of responses) mock.mockResolvedValueOnce(res)
  vi.stubGlobal('fetch', mock)
  return mock
}

/** Parse the JSON body of the recorded fetch call. */
function sentBody(mock: ReturnType<typeof vi.fn>): Record<string, unknown> {
  const init = mock.mock.calls[0]?.[1] as RequestInit
  return JSON.parse(String(init.body)) as Record<string, unknown>
}

beforeEach(() => {
  vi.unstubAllGlobals()
  configureApi({ getCsrfToken: () => null, onUnauthorized: () => {} })
})
afterEach(() => vi.unstubAllGlobals())

describe('searchBlocks', () => {
  it('posts to /api/search with the empty-query default body', async () => {
    const mock = stubFetch(jsonResponse(200, { success: true, count: 0, results: [] }))
    await searchBlocks({ query: '' })
    expect(mock.mock.calls[0]?.[0]).toBe('/api/search')
    const init = mock.mock.calls[0]?.[1] as RequestInit
    expect(init.method).toBe('POST')
    expect(sentBody(mock)).toMatchObject({ query: '' })
  })

  it('forwards category, tags, types, compact and limit', async () => {
    const mock = stubFetch(jsonResponse(200, { success: true, count: 0, results: [] }))
    await searchBlocks({ query: 'go', category: 'learnings', tags: ['a', 'b'], types: ['checkpoint'], compact: true, limit: 20 })
    expect(sentBody(mock)).toMatchObject({
      query: 'go',
      category: 'learnings',
      tags: ['a', 'b'],
      types: ['checkpoint'],
      compact: true,
      limit: 20,
    })
  })

  it('hands the signal to fetch, so an aborted search ends on the server too', async () => {
    const mock = stubFetch(jsonResponse(200, { success: true, count: 0, results: [] }))
    const { signal } = new AbortController()
    await searchBlocks({ query: 'x' }, signal)
    expect((mock.mock.calls[0]?.[1] as RequestInit).signal).toBe(signal)
  })

  it('clamps limit to the server MAX of 50', async () => {
    const mock = stubFetch(jsonResponse(200, { success: true, count: 0, results: [] }))
    await searchBlocks({ query: 'x', limit: 999 })
    expect(sentBody(mock).limit).toBe(MAX_SEARCH_LIMIT)
    expect(MAX_SEARCH_LIMIT).toBe(50)
  })

  it('returns the parsed results envelope', async () => {
    stubFetch(
      jsonResponse(200, {
        success: true,
        count: 1,
        results: [
          {
            id: 'b1',
            category: 'learnings',
            tags: [],
            title: 'T',
            content_preview: 'p',
            content_length: 1,
            scope: 'private',
            updated_at: '2026-06-14T00:00:00Z',
            created_at: '2026-06-01T00:00:00Z',
          },
        ],
      }),
    )
    const res = await searchBlocks({ query: 'go' })
    expect(res.count).toBe(1)
    expect(res.results[0]?.id).toBe('b1')
  })

  // --- W7 keyset pagination -------------------------------------------------

  it('forwards the keyset cursor (after) into the /api/search body', async () => {
    const mock = stubFetch(jsonResponse(200, { success: true, count: 0, results: [], next_after: null }))
    const after = { after_updated: '2026-06-14T12:00:00Z', after_id: 'b3' }
    await searchBlocks({ query: '', after })
    // The body must carry `after` verbatim so the server resumes the next page;
    // a wrapper that drops it (W7 stub) re-fetches page 1 → this fails.
    expect(sentBody(mock).after).toEqual(after)
  })

  it('omits after on page 1 (no cursor)', async () => {
    const mock = stubFetch(jsonResponse(200, { success: true, count: 0, results: [] }))
    await searchBlocks({ query: '' })
    expect('after' in sentBody(mock)).toBe(false)
  })

  it('parses the next_after cursor from the response', async () => {
    stubFetch(
      jsonResponse(200, {
        success: true,
        count: 1,
        results: [
          {
            id: 'b1',
            category: 'learnings',
            tags: [],
            title: 'T',
            content_preview: 'p',
            content_length: 1,
            scope: 'private',
            updated_at: '2026-06-14T12:00:00Z',
            created_at: '2026-06-01T00:00:00Z',
          },
        ],
        next_after: { after_updated: '2026-06-14T12:00:00Z', after_id: 'b1' },
      }),
    )
    const res = await searchBlocks({ query: '' })
    expect(res.next_after).toEqual({ after_updated: '2026-06-14T12:00:00Z', after_id: 'b1' })
  })
})

describe('listMeta', () => {
  it('calls the manage list-meta action', async () => {
    const mock = stubFetch(jsonResponse(200, { success: true, blocks: [] }))
    await listMeta()
    expect(mock.mock.calls[0]?.[0]).toBe('/api/manage')
    expect(sentBody(mock)).toEqual({ action: 'list-meta' })
  })

  it('returns the blocks array', async () => {
    stubFetch(
      jsonResponse(200, {
        success: true,
        blocks: [
          {
            id: 'b1',
            category: 'learnings',
            title: 'T',
            tags: [],
            scope: 'private',
            updated_at: '2026-06-14T00:00:00Z',
          },
        ],
      }),
    )
    const res = await listMeta()
    expect(res.blocks).toHaveLength(1)
    expect(res.blocks[0]?.title).toBe('T')
  })
})

describe('listCategories', () => {
  it('calls the manage list-categories action', async () => {
    const mock = stubFetch(jsonResponse(200, { success: true, categories: [] }))
    await listCategories()
    expect(mock.mock.calls[0]?.[0]).toBe('/api/manage')
    expect(sentBody(mock)).toEqual({ action: 'list-categories' })
  })

  it('returns the category counts', async () => {
    stubFetch(
      jsonResponse(200, {
        success: true,
        categories: [
          { category: 'learnings', count: 3 },
          { category: 'decisions', count: 2 },
        ],
      }),
    )
    const res = await listCategories()
    expect(res.categories).toHaveLength(2)
    expect(res.categories[0]).toEqual({ category: 'learnings', count: 3 })
  })
})

describe('storeBlock', () => {
  it('POSTs the request body verbatim to /api/store', async () => {
    const mock = stubFetch(
      jsonResponse(200, { success: true, block: { id: 'b1', category: 'learnings', title: 'T' } }),
    )
    await storeBlock({ category: 'learnings', title: 'T', content: 'body', tags: ['a'], scope: 'private' })
    expect(mock.mock.calls[0]?.[0]).toBe('/api/store')
    const init = mock.mock.calls[0]?.[1] as RequestInit
    expect(init.method).toBe('POST')
    expect(sentBody(mock)).toEqual({
      category: 'learnings',
      title: 'T',
      content: 'body',
      tags: ['a'],
      scope: 'private',
    })
  })

  it('forwards an explicit sensitivity', async () => {
    const mock = stubFetch(jsonResponse(200, { success: true, block: { id: 'b1' } }))
    await storeBlock({ category: 'c', title: 't', content: 'x', sensitivity: 'credentials' })
    expect(sentBody(mock).sensitivity).toBe('credentials')
  })
})

describe('updateBlock', () => {
  it('POSTs the manage update action with id + data', async () => {
    const mock = stubFetch(jsonResponse(200, { success: true, block: { id: 'b1' } }))
    await updateBlock('b1', { title: 'new', content: 'c2' })
    expect(mock.mock.calls[0]?.[0]).toBe('/api/manage')
    expect(sentBody(mock)).toEqual({
      action: 'update',
      id: 'b1',
      data: { title: 'new', content: 'c2' },
    })
  })

  it('carries confirm_sensitivity_downgrade through the data payload', async () => {
    const mock = stubFetch(jsonResponse(200, { success: true, block: { id: 'b1' } }))
    await updateBlock('b1', { sensitivity: 'internal', confirm_sensitivity_downgrade: true })
    const body = sentBody(mock) as { data: Record<string, unknown> }
    expect(body.data).toEqual({ sensitivity: 'internal', confirm_sensitivity_downgrade: true })
  })
})

describe('deleteBlock', () => {
  it('POSTs the manage delete action with the id', async () => {
    const mock = stubFetch(
      jsonResponse(200, {
        success: true,
        deleted: { id: 'b1', category: 'learnings', title: 'T', scope: 'private', created_at: 't', updated_at: 't' },
      }),
    )
    await deleteBlock('b1')
    expect(mock.mock.calls[0]?.[0]).toBe('/api/manage')
    const init = mock.mock.calls[0]?.[1] as RequestInit
    expect(init.method).toBe('POST')
    // Exactly {action:'delete', id} — no data payload (mirrors the handler shape).
    expect(sentBody(mock)).toEqual({ action: 'delete', id: 'b1' })
  })

  it('returns the deleted block envelope', async () => {
    stubFetch(
      jsonResponse(200, {
        success: true,
        deleted: { id: 'b9', category: 'reference', title: 'gone', scope: 'private', created_at: 't', updated_at: 't' },
      }),
    )
    const res = await deleteBlock('b9')
    expect(res.deleted.id).toBe('b9')
    expect(res.deleted.title).toBe('gone')
  })

  it('rejects the 200 {success:false} not-found envelope as ApiError', async () => {
    // handleDelete answers HTTP 200 {success:false,"Block not found"} for a
    // block the key cannot delete (not in HomeScope / already archived); apiFetch
    // rejects that envelope. (No referenced_by path exists for block delete.)
    stubFetch(jsonResponse(200, { success: false, error: 'Block not found' }))
    await expect(deleteBlock('missing')).rejects.toThrow('Block not found')
  })
})
