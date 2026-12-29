// The type facet of the block search (#342). Server-rendered and asserted on
// its markup (BlockDetail.svelte.test.ts pattern): `mount()` is unavailable in
// the node-only vitest env. Opening the list and toggling is e2e
// (blocks-type-filter.spec.ts).

import { describe, expect, it } from 'vitest'
import { render } from 'svelte/server'
import { defaultFilters, type BlockFilters } from '../../lib/blocks/filters'
import FilterPanel from './FilterPanel.svelte'

function trigger(types: string[], filters: Partial<BlockFilters> = {}): string {
  const { body } = render(FilterPanel, {
    props: { filters: { ...defaultFilters(), ...filters }, categories: [], types, scopes: [], onchange: () => {}, onreset: () => {} },
  })
  const button = /<button[^>]*aria-expanded[\s\S]*?<\/button>/.exec(body)?.[0] ?? ''
  return button.replace(/<[^>]*>/g, ' ').replace(/\s+/g, ' ').trim()
}

describe('FilterPanel type facet', () => {
  it('reads "default" while no type is named: the server decides what a text search covers', () => {
    expect(trigger(['checkpoint', 'knowledge'])).toBe('types default ▾')
  })

  it('counts the named types', () => {
    expect(trigger(['checkpoint', 'knowledge'], { types: ['checkpoint'] })).toBe('types 1/2 ▾')
  })

  it('keeps a row for a named type the registry does not list, so it can be taken off again', () => {
    expect(trigger(['knowledge'], { types: ['gone'] })).toBe('types 1/2 ▾')
    expect(trigger([], { types: ['checkpoint'] })).toBe('types 1/1 ▾')
  })

  it('shows a category of the URL that the loaded list does not carry', () => {
    const { body } = render(FilterPanel, {
      props: {
        filters: { ...defaultFilters(), category: 'gone' },
        categories: [{ category: 'learnings', count: 3 }],
        types: [],
        scopes: [],
        onchange: () => {},
        onreset: () => {},
      },
    })
    expect(body).toMatch(/<option[^>]*value="gone"[^>]*>gone</)
  })

  it('is absent when there is nothing to choose from', () => {
    expect(trigger([])).toBe('')
  })
})
