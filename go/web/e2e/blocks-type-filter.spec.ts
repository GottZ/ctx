import { test, expect, type Page } from '@playwright/test'
import { runAxeGate } from './contract/axe'
import { THEMES, VIEWPORTS, type Theme, type ViewportName } from './contract/contract'
import { expectViewportFit } from './contract/fit'
import { contracts } from './contract/registry'
import { gotoArea, seedSession, trackPageErrors } from './fixtures'
import { installLeftOutCorpus, NEVER_RANKED, TYPE_NAMES, type SentSearch } from './block-types-fixtures'

// #342: with search.leave_out_never_ranked on, the block search found no
// checkpoint, insight, system-meta or catalog by text and could not ask for
// one. The type filter names them, the URL carries the selection, and an empty
// text search says what the server left out.

async function open(page: Page, path = '/blocks', theme: Theme = 'dark'): Promise<SentSearch[]> {
  await seedSession(page, { role: 'server-admin', theme })
  const sent = await installLeftOutCorpus(page)
  await gotoArea(page, path)
  return sent
}

const typesTrigger = (page: Page) => page.getByRole('button', { name: /^types/ })
const box = (page: Page) => page.getByPlaceholder(/search blocks by keyword/)
const hits = (page: Page) => page.locator('main.content ul.results > li')
const last = (sent: SentSearch[]) => sent[sent.length - 1]

test('an empty text search names the left-out types and searches them on request', async ({ page }) => {
  const errors = trackPageErrors(page)
  const sent = await open(page)
  await box(page).fill('chain head')
  await box(page).press('Enter')

  const empty = page.getByRole('status').filter({ hasText: 'No matches' })
  await expect(empty).toContainText('Not searched, because no type is named: catalog, checkpoint, insight, system-meta.')
  expect(last(sent)).toEqual({ query: 'chain head' })

  await empty.getByRole('button', { name: 'Search them too' }).press('Enter')
  await expect(hits(page)).toHaveCount(1)
  await expect(hits(page)).toContainText('Compaction checkpoint head')
  expect(last(sent)).toEqual({ query: 'chain head', types: [...TYPE_NAMES].sort() })
  await expect(typesTrigger(page)).toHaveText(/6\/6/)
  // The button is gone with the empty state; the focus went to the list.
  await expect(page.locator('main.content .list')).toBeFocused()
  expect(errors).toEqual([])
})

test('the type filter works by keyboard and keeps the text typed next to it', async ({ page }) => {
  const sent = await open(page)
  await expect(typesTrigger(page)).toHaveText(/default/)
  await box(page).fill('chain head')
  await typesTrigger(page).focus()
  await page.keyboard.press('Enter')
  const list = page.getByRole('group', { name: 'types' })
  await expect(list.getByRole('checkbox')).toHaveCount(TYPE_NAMES.length)
  await list.getByRole('checkbox', { name: 'checkpoint' }).press('Space')
  await expect(hits(page)).toHaveCount(1)
  expect(last(sent)).toEqual({ query: 'chain head', types: ['checkpoint'] })
  // Several types in a row: the list stays open.
  await list.getByRole('checkbox', { name: 'insight' }).press('Space')
  await expect(typesTrigger(page)).toHaveText(/2\/6/)
  await expect.poll(() => last(sent).types).toEqual(['checkpoint', 'insight'])
  await list.getByRole('checkbox', { name: 'checkpoint' }).press('Space')
  await expect.poll(() => last(sent).types).toEqual(['insight'])
  await list.getByRole('button', { name: 'all' }).press('Enter')
  await expect.poll(() => last(sent).types).toEqual([...TYPE_NAMES].sort())
  await list.getByRole('button', { name: 'none' }).press('Enter')
  await expect.poll(() => last(sent)).toEqual({ query: 'chain head' })
  await expect(typesTrigger(page)).toHaveText(/default/)
  await page.keyboard.press('Escape')
  await expect(list).toBeHidden()
  await expect(typesTrigger(page)).toBeFocused()
  await expect(box(page)).toHaveValue('chain head')
})

test('the URL carries the filters: reload, link and reset', async ({ page }) => {
  const sent = await open(page, '/blocks?q=chain+head&type=checkpoint')
  await expect(hits(page)).toHaveCount(1)
  expect(sent).toEqual([{ query: 'chain head', types: ['checkpoint'] }])
  await expect(box(page)).toHaveValue('chain head')
  await expect(typesTrigger(page)).toHaveText(/1\/6/)

  await typesTrigger(page).click()
  await page.getByRole('checkbox', { name: 'insight' }).check()
  await expect(page).toHaveURL(/\/blocks\?q=chain\+head&type=checkpoint&type=insight$/)
  await page.reload()
  await expect(typesTrigger(page)).toHaveText(/2\/6/)
  expect(last(sent)).toEqual({ query: 'chain head', types: ['checkpoint', 'insight'] })

  await page.getByRole('button', { name: 'reset filters' }).click()
  await expect(page).toHaveURL(/\/blocks$/)
  await expect(box(page)).toHaveValue('')
  await expect(typesTrigger(page)).toHaveText(/default/)
  expect(last(sent)).toEqual({ query: '' })
})

test('the rail entry and Back move the list with the URL', async ({ page }) => {
  const sent = await open(page, '/blocks?q=chain+head&type=checkpoint')
  await expect(typesTrigger(page)).toHaveText(/1\/6/)
  await page.getByRole('link', { name: 'Blocks' }).click()
  await expect(page).toHaveURL(/\/blocks$/)
  await expect(typesTrigger(page)).toHaveText(/default/)
  await expect(box(page)).toHaveValue('')
  expect(sent).toEqual([{ query: 'chain head', types: ['checkpoint'] }, { query: '' }])

  await page.goBack()
  await expect(page).toHaveURL(/type=checkpoint$/)
  await expect(typesTrigger(page)).toHaveText(/1\/6/)
  await expect(box(page)).toHaveValue('chain head')
  expect(last(sent)).toEqual({ query: 'chain head', types: ['checkpoint'] })

  // Also after a filter picked here: the router did not write that URL.
  await page.getByRole('button', { name: 'reset filters' }).click()
  await typesTrigger(page).click()
  await page.getByRole('checkbox', { name: 'insight' }).check()
  await expect(page).toHaveURL(/type=insight$/)
  await page.getByRole('link', { name: 'Blocks' }).click()
  await expect(page).toHaveURL(/\/blocks$/)
  await expect(typesTrigger(page)).toHaveText(/default/)

  // Leaving the page is not a new filter: no search on the way out.
  await page.goBack()
  await expect(typesTrigger(page)).toHaveText(/1\/6/)
  const before = sent.length
  await page.getByRole('link', { name: 'Graph' }).click()
  await expect(page.getByPlaceholder(/pick a hit to focus/)).toBeVisible()
  expect(sent).toHaveLength(before)
})

test('a new search does not wait for a slow one, and ends it', async ({ page }) => {
  await open(page)
  await page.route('**/api/search', (route) => {
    // The slow search is never answered; everything else goes to the corpus.
    if ((route.request().postDataJSON() as SentSearch).query !== 'slow') return route.fallback()
  })
  const aborted = page.waitForEvent('requestfailed', (r) => r.url().endsWith('/api/search'))
  await box(page).fill('slow')
  await box(page).press('Enter')
  await expect(page.getByText('loading…')).toBeVisible()
  await box(page).fill('chain head')
  await box(page).press('Enter')
  expect((await aborted).postDataJSON()).toEqual({ query: 'slow' })
  await expect(page.getByRole('button', { name: 'Search them too' })).toBeVisible()
})

test('a named type the registry does not list can be taken off by keyboard', async ({ page }) => {
  const sent = await open(page, '/blocks?type=b-note')
  await typesTrigger(page).click()
  const row = page.getByRole('checkbox', { name: 'b-note' })
  await row.press('Space')
  await expect.poll(() => last(sent)).toEqual({ query: '' })
  await expect(row).toBeFocused()
  await expect(row).not.toBeChecked()
  await page.keyboard.press('Escape')
  await expect(typesTrigger(page)).toBeFocused()
})

test('an empty search over named types says that only they were searched', async ({ page }) => {
  await open(page, '/blocks?q=chain+head&type=insight')
  await expect(page.getByRole('status').filter({ hasText: 'No matches' })).toContainText('Only the named types were searched.')
})

test('an empty listing under a filter does not claim an empty corpus', async ({ page }) => {
  await seedSession(page, { role: 'server-admin', state: 'empty' })
  await gotoArea(page, '/blocks?type=insight')
  await expect(page.getByRole('status').filter({ hasText: 'No matches' })).toContainText('No block matches these filters')
  await expect(page.getByText('Your corpus is empty')).toBeHidden()
  await page.getByRole('button', { name: 'reset filters' }).click()
  await expect(page.getByText('Your corpus is empty')).toBeVisible()
})

// The registry scans /blocks in its default state only; the offer of the empty
// search and the open list never enter that DOM. Two scans: with the list open
// over the offer, axe counts the covered button as a neighbour of a checkbox
// (target-size spacing), though nobody can hit it there.
for (const theme of THEMES) {
  for (const viewport of Object.keys(VIEWPORTS) as ViewportName[]) {
    test(`offer and open type list: axe and fit, ${theme} ${viewport}`, { tag: '@a11y' }, async ({ page }, testInfo) => {
      const contract = contracts.find((c) => c.route === '/blocks')
      if (!contract) throw new Error('blocks contract missing from registry')
      await page.setViewportSize(VIEWPORTS[viewport])
      await open(page, '/blocks?q=chain+head', theme)
      await expect(page.locator('html')).toHaveAttribute('data-theme', theme)
      const offer = page.getByRole('button', { name: 'Search them too' })
      await expect(offer).toBeVisible()
      await runAxeGate(page, contract, theme, viewport, testInfo)
      await expectViewportFit(page)

      await offer.click()
      await expect(hits(page)).toHaveCount(1)
      await typesTrigger(page).click()
      await expect(page.getByRole('group', { name: 'types' })).toBeInViewport({ ratio: 1 })
      await runAxeGate(page, contract, theme, viewport, testInfo)
      await expectViewportFit(page)
    })
  }
}

test('the graph search names the left-out types and links to the block search', async ({ page }) => {
  await open(page, '/graph')
  const search = page.getByPlaceholder(/pick a hit to focus/)
  await search.fill('chain head')
  await search.press('Enter')
  const empty = page.getByRole('status').filter({ hasText: 'no FTS match' })
  await expect(empty).toContainText(NEVER_RANKED.join(', '))
  await empty.getByRole('link', { name: 'search them in Blocks' }).click()
  await expect(page).toHaveURL(/\/blocks\?q=chain\+head&type=catalog&type=checkpoint&type=insight&type=system-meta$/)
  await expect(hits(page)).toContainText('Compaction checkpoint head')
})
