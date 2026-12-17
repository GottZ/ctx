// @vitest-environment jsdom
//
// DOMPurify advisories GHSA-qm7q-q8h9-jg8q (fixed in 3.4.18) and
// GHSA-hrxw-jjj6-2g2j (fixed in 3.5.0). With SAFE_FOR_TEMPLATES a sanitized
// string held no {{ or }}, yet a second parse joined the text around a nested
// <form> (or around end tags the template scrub had orphaned) into one live
// {{…}} expression, which a template engine that compiles the DOM then ran.
//
// The SPA is not exposed, for two independent reasons: renderMarkdown calls
// DOMPurify with the default config (no SAFE_FOR_TEMPLATES), and markdown-it
// html:false turns the raw <form>/<b> markup of both payloads into text before
// DOMPurify sees it. The {@html} sinks are Svelte, which compiles at build time
// and never evaluates expressions inside inserted HTML.
//
// The first block runs the advisory inputs through the real pipeline: the
// markup must come out as text, and the output must come back unchanged from a
// second parse. With raw HTML let through (markdown-it html:true) three of its
// four cases fail, the nested <form> payload on both checks. The second block
// pins the library floor on a fresh instance without the app's hooks:
// SAFE_FOR_TEMPLATES output must stay free of {{ and }} after a reparse. It is
// red on 3.4.17 and green on 3.5.0, so a downgrade below the fixed version
// turns it red; that matters on the day the app opts into SAFE_FOR_TEMPLATES.

import { describe, expect, it } from 'vitest'
import DOMPurify from 'dompurify'
import { renderMarkdown } from './markdown'

// The advisory payloads, byte for byte (GHSA-hrxw-jjj6-2g2j and variant 1 of
// GHSA-qm7q-q8h9-jg8q: nested <form>; variant 2 of GHSA-qm7q-q8h9-jg8q:
// orphaned end tags after the serialized-string scrub).
const NESTED_FORM = "<form><div>{</form><form>{constructor.constructor('alert(1)')()}</form>}"
const ORPHANED_END_TAGS = "<b><i>}<x></x>}{</i>{constructor.constructor('alert(1)')()}</b>}"
const PAYLOADS = [
  ['nested <form>', NESTED_FORM],
  ['orphaned end tags', ORPHANED_END_TAGS],
] as const

function parse(html: string): HTMLElement {
  const div = document.createElement('div')
  div.innerHTML = html
  return div
}

describe('renderMarkdown — the advisory payloads stay text', () => {
  for (const [name, payload] of PAYLOADS) {
    it(`${name}: no element of the payload survives, the markup is text`, () => {
      const root = parse(renderMarkdown(payload))
      expect(root.querySelector('form, div, b, i, x')).toBeNull()
      // markdown-it ends the paragraph with a newline after </p>.
      expect(root.textContent?.trim()).toBe(payload)
    })

    it(`${name}: the output is stable under a second parse`, () => {
      const out = renderMarkdown(payload)
      expect(parse(out).innerHTML).toBe(out)
    })
  }
})

describe('DOMPurify floor — SAFE_FOR_TEMPLATES output stays template-free after a reparse', () => {
  // A fresh instance: the shared default one carries the hooks of markdown.ts.
  const purify = DOMPurify(window)
  const cfg = { SAFE_FOR_TEMPLATES: true }

  it('control: a plain {{…}} expression is scrubbed', () => {
    const clean = purify.sanitize("<p>{{constructor.constructor('alert(1)')()}}</p>", cfg)
    expect(parse(clean).textContent).not.toMatch(/\{\{|\}\}/)
  })

  for (const [name, payload] of PAYLOADS) {
    it(`${name}: no {{ or }} after the sanitized string is parsed again`, () => {
      const clean = purify.sanitize(payload, cfg)
      expect(parse(clean).textContent).not.toMatch(/\{\{|\}\}/)
    })
  }
})
