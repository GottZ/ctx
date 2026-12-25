import type { Page, Route } from '@playwright/test'

// A corpus on an instance with search.leave_out_never_ranked on (#342). The
// search answers by the server's rule (store.SearchTypesExclude): a text search
// that names no type leaves the never-ranked types out and says so in
// filters.types_exclude; a listing and a search that names types leave nothing
// out. One checkpoint matches the text, no block of a ranked type does.

export const NEVER_RANKED = ['catalog', 'checkpoint', 'insight', 'system-meta']
export const TYPE_NAMES = [...NEVER_RANKED, 'audit-trail', 'knowledge']

const CHECKPOINT = {
  id: '550e8400-e29b-41d4-a716-4466554403a1',
  category: 'compaction-checkpoints',
  tags: ['checkpoint-head'],
  title: 'Compaction checkpoint head',
  content_preview: 'chain head of a session',
  content_length: 512,
  scope: 'home',
  sensitivity: 'internal',
  updated_at: '2026-12-20T10:00:00Z',
  created_at: '2026-12-20T10:00:00Z',
}

export interface SentSearch {
  query: string
  types?: string[]
  category?: string
}

/** Serve GET /api/types and POST /api/search; returns the bodies as they come in. */
export async function installLeftOutCorpus(page: Page): Promise<SentSearch[]> {
  const sent: SentSearch[] = []
  await page.route('**/api/types', (route: Route) =>
    route.fulfill({ json: { success: true, types: TYPE_NAMES.map((name) => ({ name })) } }),
  )
  await page.route('**/api/search', (route: Route) => {
    const body = route.request().postDataJSON() as SentSearch
    sent.push(body)
    const named = body.types ?? []
    const results = body.query === '' || named.includes('checkpoint') ? [CHECKPOINT] : []
    return route.fulfill({
      json: {
        success: true,
        count: results.length,
        results,
        next_after: null,
        filters: {
          query: body.query || null,
          types: named.length > 0 ? named : null,
          types_exclude: body.query !== '' && named.length === 0 ? NEVER_RANKED : null,
        },
      },
    })
  })
  return sent
}
