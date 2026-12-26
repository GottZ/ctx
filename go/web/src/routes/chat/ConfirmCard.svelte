<script module lang="ts">
  /**
   * What a failed confirm leaves of the card. A lost answer (status 0) or a
   * server fault is no verdict on it: the server spends it only together with
   * its write, so asking again executes the write or says that it was executed.
   */
  export function phaseAfterFailure(status: number): 'open' | 'failed' {
    return status === 0 || status >= 500 ? 'open' : 'failed'
  }

  /**
   * The level a confirm answered, by payload hash: what the block is stored at,
   * whatever the conversation does later (issue #750). Outside the card,
   * because the stored turn brings a new one in the place of the live one.
   */
  export const storedAt = $state<Record<string, string>>({})
</script>

<script lang="ts">
  // Write-confirmation card (F6-C6 D-W6b, design 06 §3.8 pending_action line):
  // the human-in-the-loop mechanism of the chat harness. Rendered for every
  // staged ctx_store result — live from the tool_result event and after a
  // session reload from the persisted tool message (render.ts). Confirm calls
  // POST /api/confirm (Cookie-Session + X-CSRF-Token via apiFetch, OAuth R4);
  // dismiss is CLIENT-side only: the stage simply expires server-side
  // (confirm_ttl) and the retention ticker evicts it — no discard endpoint.
  import { toApiError } from '../../lib/api'
  import { confirmWrite } from '../../lib/chat/api'
  import { cardLevel } from '../../lib/chat/status'
  import type { StagedWriteInfo } from '../../lib/chat/types'

  // conversation is the level the chat has reached (conversationLevel).
  let { staged, conversation }: { staged: StagedWriteInfo; conversation: string } = $props()

  type Phase = 'open' | 'confirming' | 'confirmed' | 'dismissed' | 'failed'
  let acted = $state<Phase>('open')
  // A card the server kept the stored level of was confirmed (issue #750).
  const phase = $derived(acted === 'open' && staged.stored ? 'confirmed' : acted)
  let resultText = $state('')

  // D-W6c: the card carries both forms — a staged NEW block (op 'store') and
  // a staged field-level update (op 'update', with the hash-bound field list).
  const isUpdate = $derived(staged.op === 'update')

  // The level the block is stored at (issue #750).
  const at = $derived(cardLevel(staged, conversation))
  const level = $derived(storedAt[staged.payload_hash] ?? staged.stored ?? at.level)

  const expiry = $derived.by(() => {
    if (!staged.expires_at) return 'never expires'
    const t = new Date(staged.expires_at)
    return Number.isNaN(t.getTime()) ? staged.expires_at : `expires ${t.toLocaleString()}`
  })

  async function confirm(): Promise<void> {
    acted = 'confirming'
    resultText = ''
    try {
      const res = await confirmWrite(staged.payload_hash)
      resultText = `${isUpdate ? 'updated' : 'saved'}: ${res.block.title} (${res.block.id.slice(0, 8)}…)`
      if (res.block.sensitivity) storedAt[staged.payload_hash] = res.block.sensitivity
      acted = 'confirmed'
    } catch (err) {
      const e = toApiError(err)
      resultText = e.message
      acted = phaseAfterFailure(e.status)
    }
  }

  function dismiss(): void {
    acted = 'dismissed'
  }
</script>

<div class="confirm" class:done={phase === 'confirmed'} class:failed={phase === 'failed'}>
  <div class="head">
    <span class="badge">{isUpdate ? 'staged update' : 'staged write'}</span>
    <span class="title">{staged.title}</span>
    <span class="cat">{staged.category}</span>
  </div>
  <div class="meta">
    <span>scope <b>{staged.scope}</b></span>
    {#if level}<span>sensitivity <b>{level}</b></span>{/if}
    {#if isUpdate && staged.update_fields?.length}
      <span>changes <b>{staged.update_fields.join(', ')}</b></span>
    {/if}
    {#if staged.content_chars > 0}<span>{staged.content_chars} chars</span>{/if}
    <span class="hash" title={staged.payload_hash}>{staged.payload_hash.slice(0, 12)}…</span>
  </div>
  {#if at.without && level !== at.without}
    <div class="raised">The level of this conversation; without it the block would be at <b>{at.without}</b>.</div>
  {/if}
  {#if staged.content_preview}
    <pre class="preview">{staged.content_preview}</pre>
  {/if}

  {#if phase === 'open' || phase === 'confirming'}
    <div class="actions">
      <button class="ok" type="button" disabled={phase === 'confirming'} onclick={confirm}>
        {phase === 'confirming' ? 'confirming…' : isUpdate ? 'Confirm & update' : 'Confirm & save'}
      </button>
      <button class="no" type="button" disabled={phase === 'confirming'} onclick={dismiss}>Dismiss</button>
      <span class="expiry">{expiry}</span>
    </div>
    {#if resultText}<div class="result err-text" role="alert">✗ {resultText}</div>{/if}
  {:else if phase === 'confirmed'}
    <div class="result ok-text" role="status">✓ {resultText || 'saved'}</div>
  {:else if phase === 'dismissed'}
    <div class="result dim" role="status">dismissed — the stage {expiry === 'never expires' ? 'stays pending' : expiry}</div>
  {:else}
    <div class="result err-text" role="alert">✗ {resultText}</div>
  {/if}
</div>

<style>
  .confirm {
    border: 1px solid var(--warn);
    border-radius: var(--radius);
    background: var(--surface-1);
    margin: var(--space-1) 0;
    padding: var(--space-2) var(--space-3);
    font-size: var(--fs-sm);
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
  }
  .confirm.done {
    border-color: var(--border);
  }
  .confirm.failed {
    border-color: var(--danger-dim);
  }
  .head {
    display: flex;
    align-items: baseline;
    gap: var(--space-2);
    flex-wrap: wrap;
  }
  .badge {
    font-family: var(--font-mono);
    font-size: var(--label-size);
    letter-spacing: var(--label-tracking);
    text-transform: uppercase;
    color: var(--warn);
  }
  .title {
    color: var(--text);
    font-weight: var(--fw-semibold);
  }
  .cat {
    color: var(--text-faint);
    font-family: var(--font-mono);
    font-size: var(--label-size);
  }
  .meta {
    display: flex;
    gap: var(--space-3);
    flex-wrap: wrap;
    color: var(--text-faint);
    font-family: var(--font-mono);
    font-size: var(--fs-xs);
  }
  .meta b {
    color: var(--text-dim);
    font-weight: var(--fw-semibold);
  }
  .raised {
    color: var(--text-dim);
  }
  .hash {
    margin-left: auto;
  }
  .preview {
    margin: 0;
    white-space: pre-wrap;
    word-break: break-word;
    font-family: var(--font-mono);
    font-size: var(--fs-xs);
    color: var(--text-dim);
    background: var(--surface-0);
    border-radius: var(--radius);
    padding: var(--space-2);
    max-height: 10rem;
    overflow: auto;
  }
  .actions {
    display: flex;
    align-items: center;
    gap: var(--space-2);
  }
  .expiry {
    margin-left: auto;
    color: var(--text-faint);
    font-family: var(--font-mono);
    font-size: var(--label-size);
  }
  .result {
    font-family: var(--font-mono);
    font-size: var(--fs-xs);
  }
  .ok-text {
    color: var(--ok, var(--accent));
  }
  .err-text {
    color: var(--danger);
  }
  .dim {
    color: var(--text-faint);
  }
</style>
