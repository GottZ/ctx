<script lang="ts">
  // The composer: a growing textarea, Enter to send (Shift+Enter for a newline),
  // and a button that flips to Abort while a turn streams. The abort is also
  // wired to beforeunload by ChatPage so navigating away frees the slot.
  // Above it, the status line (issue #750): token use and speed of the last
  // turn, and the floor warning of the open chat (lib/chat/status.ts).
  import { statusLine } from '../../lib/chat/status'
  import type { ChatStore } from '../../lib/chat/store.svelte'

  let { store }: { store: ChatStore } = $props()

  let text = $state('')

  const line = $derived(statusLine(store))

  function send(): void {
    const t = text.trim()
    if (t === '' || store.streaming) return
    text = ''
    void store.send(t)
  }

  function onKeydown(e: KeyboardEvent): void {
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault()
      send()
    }
  }
</script>

<div class="composer">
  {#if line.warning || line.usage}
    <p class="status" role="status" aria-atomic="false">
      {#if line.warning}<span class="warn" class:sent={line.sent}>⚠ {line.sent ? 'Sent anyway: ' : ''}{line.warning}</span>{/if}
      {#if line.usage}<span>{line.usage}</span>{/if}
    </p>
  {/if}
  <textarea
    bind:value={text}
    onkeydown={onKeydown}
    rows="2"
    placeholder="Ask the knowledge store… (Enter to send, Shift+Enter for a newline)"
    disabled={store.streaming}
    aria-label="message"
  ></textarea>
  {#if store.streaming}
    <button class="abort" type="button" onclick={() => store.abort()}>Abort</button>
  {:else}
    <button class="send" type="button" onclick={send} disabled={text.trim() === ''}>Send</button>
  {/if}
</div>

<style>
  .composer {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2);
    padding: var(--space-2) var(--space-3);
    border-top: 1px solid var(--border);
    background: var(--surface-1);
  }
  textarea {
    flex: 1;
    resize: vertical;
    min-height: 2.5rem;
    max-height: 12rem;
    font-family: var(--font-ui);
    font-size: var(--fs-md);
    padding: var(--space-2);
    background: var(--surface-0);
    color: var(--text);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }
  textarea:disabled {
    opacity: 0.6;
  }
  button {
    align-self: flex-end;
  }
  .abort {
    color: var(--danger);
    border-color: var(--danger-dim);
  }
  .status {
    flex-basis: 100%;
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-1) var(--space-3);
    margin: 0;
    font-size: var(--fs-sm);
    color: var(--text-dim);
    overflow-wrap: anywhere;
  }
  .warn:not(.sent) {
    color: var(--warn);
  }
</style>
