<script lang="ts">
  // Backend create/edit dialog (design §3.5). The backend is edited as ONE
  // tuple (host+protocol+model_map+api_key_ref together — a host flip without a
  // protocol flip 404s). Built on the shared Modal shell (design 05 §7 Q9 — the
  // native <dialog>+showModal wiring lives in lib/ui/Modal.svelte). Trust
  // ELEVATION needs an explicit in-dialog confirm step → confirm_trust_elevation
  // :true; the server stays authoritative (it 400s without it). On edit only the
  // changed fields are PATCHed (backendDiff). A ctx model key for a plain http://
  // base_url needs a confirm too, and only the server can tell: the dialog holds
  // the secret's name. Its refusal opens the checkbox.
  import { untrack } from 'svelte'
  import { toApiError } from '../../../lib/api'
  import { testEmbedEquivalence } from '../../../lib/api/backends'
  import type { BackendListItem, EmbedEquivalenceResult } from '../../../lib/api/types'
  import {
    asksPlaintextConfirm,
    backendDiff,
    createSpec,
    draftFromBackend,
    fieldErrors,
    isEmptySpec,
    isTrustElevation,
    LOCALITIES,
    modelMapToRows,
    PROTOCOLS,
    PROVIDER_CLASSES,
    rowsToModelMap,
    TRUST_LEVELS,
    trustRank,
    type BackendFieldError,
    type ModelMapRow,
  } from '../../../lib/backends'
  import ModelMapEditor from './ModelMapEditor.svelte'
  import RolesSelect from './RolesSelect.svelte'
  import Modal from '../../../lib/ui/Modal.svelte'

  let {
    mode,
    backend = null,
    profileOptions = [],
    save,
    onclose,
  }: {
    mode: 'create' | 'edit'
    backend?: BackendListItem | null
    /** The disable-profiles the checkbox section offers (name + label). */
    profileOptions?: { name: string; label: string }[]
    /** Returns the server warnings on success; throws ApiError on failure. */
    save: (args: {
      mode: 'create' | 'edit'
      name: string
      original: BackendListItem | null
      draft: ReturnType<typeof draftFromBackend>
      confirmTrust: boolean
      confirmPlaintext: boolean
    }) => Promise<string[]>
    onclose: () => void
  } = $props()

  // The dialog is mounted fresh per open (modal — the table behind is inert),
  // so the props are a one-shot snapshot; untrack reads them as initial values
  // for the editable draft without Svelte flagging a missed reactive capture.
  const init = untrack(() => {
    const b = backend
    const d = b ? draftFromBackend(b) : null
    return {
      name: b?.name ?? '',
      baseUrl: d?.base_url ?? '',
      protocol: d?.protocol ?? 'openai',
      providerClass: d?.provider_class ?? 'generic',
      apiKeyRef: d?.api_key_ref ?? '',
      locality: d?.locality ?? '',
      numCtx: d?.num_ctx ?? 0,
      trust: d?.trust ?? 'public',
      roles: d ? [...d.roles] : [],
      mmRows: b ? modelMapToRows(b.model_map) : [],
      disableProfiles: d ? [...d.disable_profiles] : [],
    }
  })

  let name = $state(init.name)
  let baseUrl = $state(init.baseUrl)
  let protocol = $state(init.protocol)
  let providerClass = $state(init.providerClass)
  let apiKeyRef = $state(init.apiKeyRef)
  let locality = $state(init.locality)
  let numCtx = $state(init.numCtx)
  let trust = $state(init.trust)
  let roles = $state<string[]>(init.roles)
  let mmRows = $state<ModelMapRow[]>(init.mmRows)
  let disableProfiles = $state<string[]>(init.disableProfiles)

  // Toggle this backend's membership in a disable-profile (092, U01-W6). The
  // server resolves names → ids and syncs the join on save; it stays
  // authoritative on scope (a cross-scope pairing 422s).
  function toggleProfile(name: string, on: boolean): void {
    disableProfiles = on ? [...new Set([...disableProfiles, name])] : disableProfiles.filter((p) => p !== name)
  }

  let saving = $state(false)
  let error = $state<string | null>(null)
  let fieldErrs = $state<BackendFieldError[]>([])
  let confirmStep = $state(false)

  // Embed-equivalence probe (backends_embed_equiv.go): earns the
  // metadata.embed_equivalence_verified flag the validate.go 422 demands of an
  // external embed backend. The verified result's metadata_patch is folded into
  // the save payload; any spec edit after a verdict invalidates it (the proof
  // covered a different tuple).
  let equiv = $state<EmbedEquivalenceResult | null>(null)
  let equivRunning = $state(false)
  let equivFingerprint = $state<string | null>(null)
  const embedRoleSelected = $derived(roles.includes('embed') || roles.includes('dream-embed'))

  // The proof covers ONE spec tuple: any edit after the verdict makes it
  // stale — the badge greys out and the patch is NOT sent on save.
  const specFingerprint = $derived(
    JSON.stringify([baseUrl, protocol, providerClass, apiKeyRef, locality, numCtx, roles, mmRows]),
  )
  const equivStale = $derived(equiv !== null && equivFingerprint !== specFingerprint)
  const equivArmed = $derived(equiv?.verified === true && equiv.metadata_patch !== undefined && !equivStale)

  // The plaintext confirm (confirm_plaintext_credential) covers ONE host and
  // key: the pair the server refused, and the pair the box was ticked for.
  // Another host or ref asks anew.
  const keyRoute = $derived(JSON.stringify([baseUrl.trim(), apiKeyRef.trim()]))
  let plaintextRefused = $state<string | null>(null)
  let plaintextConfirmed = $state<string | null>(null)
  const confirmPlaintext = $derived(plaintextConfirmed === keyRoute)

  // route is the pair the failed request carried: the fields stay editable
  // while the cosine test runs.
  function showFailure(err: unknown, route: string): void {
    error = toApiError(err).message
    if (asksPlaintextConfirm(err)) plaintextRefused = route
  }

  async function runEquivTest(): Promise<void> {
    equivRunning = true
    error = null
    const fingerprint = specFingerprint
    const route = keyRoute
    try {
      equiv = await testEmbedEquivalence({ name: name.trim() || undefined, ...collectDraft() }, backend?.id, {
        confirmPlaintextCredential: confirmPlaintext,
      })
      equivFingerprint = fingerprint
    } catch (err) {
      showFailure(err, route)
    } finally {
      equivRunning = false
    }
  }

  // Locality is auto-derived from base_url on create, so offer "(auto)" there;
  // on edit the backend already has one (LOCALITIES only).
  const localityOptions = $derived(mode === 'create' ? ['', ...LOCALITIES] : [...LOCALITIES])

  // Live elevation flag: create non-public, or edit raising the rank.
  const elevation = $derived(
    mode === 'create' ? trust !== 'public' : backend !== null && isTrustElevation(backend.trust, trust),
  )
  // Downgrade (edit, rank fell): no confirm, but show which pipelines this
  // backend serves — declaratively from roles (llmlog has blind spots, §3.5).
  const downgrade = $derived(mode === 'edit' && backend !== null && trustRank(trust) < trustRank(backend.trust))

  let dialogEl: HTMLDialogElement | undefined = $state()

  function collectDraft() {
    const d: ReturnType<typeof draftFromBackend> = {
      base_url: baseUrl.trim(),
      protocol,
      provider_class: providerClass,
      api_key_ref: apiKeyRef.trim(),
      locality,
      num_ctx: numCtx,
      trust,
      roles,
      model_map: rowsToModelMap(mmRows),
      disable_profiles: disableProfiles,
    }
    if (equivArmed && equiv?.metadata_patch) d.metadata = equiv.metadata_patch
    return d
  }

  function clientError(): string | null {
    if (mode === 'create' && name.trim() === '') return 'name is required'
    if (baseUrl.trim() === '') return 'base_url is required'
    return null
  }

  async function commit(): Promise<void> {
    const ce = clientError()
    if (ce) {
      error = ce
      return
    }
    // First click on an elevating change → show the confirm step, do not send.
    if (elevation && !confirmStep) {
      confirmStep = true
      return
    }
    saving = true
    error = null
    fieldErrs = []
    const route = keyRoute
    try {
      const warnings = await save({
        mode,
        name: name.trim(),
        original: backend,
        draft: collectDraft(),
        confirmTrust: elevation,
        confirmPlaintext,
      })
      void warnings
      dialogEl?.close()
    } catch (err) {
      showFailure(err, route)
      fieldErrs = fieldErrors(err)
      confirmStep = false // back to the form to fix
    } finally {
      saving = false
    }
  }

  const trustTip = $derived(TRUST_LEVELS.find((t) => t.value === trust)?.tip ?? '')
</script>

<!-- dismissable={!saving}: Esc while the save round-trip runs would tear the
     dialog down mid-flight and lose the error the server may answer with —
     the same busy guard the header × and Cancel carry. -->
<Modal bind:dialogEl width="42rem" dismissable={!saving} ariaLabelledby="backend-dialog-title" {onclose}>
  <form
    method="dialog"
    onsubmit={(e) => {
      e.preventDefault()
      void commit()
    }}
  >
    <header>
      <h2 id="backend-dialog-title">{mode === 'create' ? 'New backend' : `Edit ${backend?.name}`}</h2>
      <button type="button" class="x" title="close" aria-label="close" disabled={saving} onclick={() => dialogEl?.close()}>×</button>
    </header>

    <div class="body">
      <label class="field">
        <span class="lbl">name {mode === 'edit' ? '(immutable)' : ''}</span>
        <input
          type="text"
          spellcheck="false"
          placeholder="stable handle, e.g. herbert-chat"
          disabled={mode === 'edit' || saving}
          bind:value={name}
        />
      </label>

      <div class="two">
        <label class="field">
          <span class="lbl">base_url</span>
          <input type="text" spellcheck="false" placeholder="http://host:port" disabled={saving} bind:value={baseUrl} />
        </label>
        <label class="field narrow">
          <span class="lbl">protocol</span>
          <select disabled={saving} bind:value={protocol}>
            {#each PROTOCOLS as p (p)}<option value={p}>{p}</option>{/each}
          </select>
        </label>
      </div>

      <div class="two">
        <label class="field narrow">
          <span class="lbl">provider_class</span>
          <select disabled={saving} bind:value={providerClass}>
            {#each PROVIDER_CLASSES as c (c)}<option value={c}>{c}</option>{/each}
          </select>
        </label>
        <label class="field narrow">
          <span class="lbl">locality</span>
          <select disabled={saving} bind:value={locality}>
            {#each localityOptions as l (l)}
              <option value={l}>{l === '' ? '(auto from host)' : l}</option>
            {/each}
          </select>
        </label>
        <label class="field narrow">
          <span class="lbl">num_ctx</span>
          <input
            type="number"
            step="1"
            min="0"
            disabled={saving}
            value={numCtx}
            oninput={(e) => (numCtx = parseInt(e.currentTarget.value, 10) || 0)}
          />
        </label>
      </div>

      <label class="field">
        <span class="lbl">trust</span>
        <select disabled={saving} bind:value={trust}>
          {#each TRUST_LEVELS as t (t.value)}<option value={t.value} title={t.tip}>{t.value}</option>{/each}
        </select>
        <span class="hint">{trustTip}</span>
      </label>

      {#if elevation}
        <p class="problem warn" role="status">
          {mode === 'create'
            ? `trust "${trust}" is above public — more sensitive content may flow to this backend; you'll confirm on save`
            : `raising trust ${backend?.trust} → ${trust} (rank ${trustRank(backend?.trust ?? '')}→${trustRank(trust)}) — confirm on save`}
        </p>
      {:else if downgrade}
        <p class="problem warn" role="status">
          lowering trust {backend?.trust} → {trust}. This backend serves:
          <strong>{backend && backend.roles.length > 0 ? backend.roles.join(', ') : '—'}</strong>. Enforcement is
          server-side and fail-closed.
        </p>
      {/if}

      <label class="field">
        <span class="lbl">api_key_ref</span>
        <input
          type="text"
          spellcheck="false"
          placeholder="secret name (create it in the vault below) — never the value"
          disabled={saving}
          bind:value={apiKeyRef}
        />
      </label>

      <div class="field">
        <span class="lbl">roles</span>
        <RolesSelect value={roles} disabled={saving} onchange={(r) => (roles = r)} />
      </div>

      <div class="field">
        <span class="lbl">model_map</span>
        <ModelMapEditor rows={mmRows} disabled={saving} onchange={(r) => (mmRows = r)} />
      </div>

      {#if profileOptions.length > 0}
        <div class="field">
          <span class="lbl">Abschaltprofile</span>
          <span class="hint">Dieses Backend wird deaktiviert durch:</span>
          <div class="profiles">
            {#each profileOptions as p (p.name)}
              <label class="pcheck">
                <input
                  type="checkbox"
                  checked={disableProfiles.includes(p.name)}
                  disabled={saving}
                  onchange={(e) => toggleProfile(p.name, e.currentTarget.checked)}
                />
                {p.label !== '' ? p.label : p.name}
              </label>
            {/each}
          </div>
        </div>
      {/if}

      {#if error}
        <p class="problem error" role="alert">{error}</p>
      {/if}
      {#if plaintextRefused === keyRoute}
        <label class="pcheck">
          <input
            type="checkbox"
            checked={confirmPlaintext}
            disabled={saving || equivRunning}
            onchange={(e) => (plaintextConfirmed = e.currentTarget.checked ? keyRoute : null)}
          />
          send this ctx model key unencrypted to {baseUrl.trim()}
        </label>
      {/if}
      {#each fieldErrs as fe (fe.field)}
        <p class="problem error" role="alert"><code>{fe.field}</code>: {fe.message}</p>
      {/each}
    </div>

    <footer>
      {#if embedRoleSelected && equiv}
        {#if equiv.verified && !equivStale}
          <p class="equiv ok" role="status">
            vector-space equivalence verified — min cosine {equiv.min_cosine?.toFixed(6)} (threshold {equiv.threshold})
            vs <code>{equiv.reference?.name}</code>; <code>metadata.embed_equivalence_verified</code> rides on save
          </p>
        {:else if equiv.verified && equivStale}
          <p class="equiv stale" role="status">
            equivalence proof is stale — the spec changed after the test; run the cosine-test again
          </p>
        {:else}
          <p class="equiv fail" role="status">
            {equiv.failure
              ? `cosine-test failed: ${equiv.failure}`
              : `not equivalent — min cosine ${equiv.min_cosine?.toFixed(6)} below threshold ${equiv.threshold} vs ${equiv.reference?.name}`}
          </p>
        {/if}
      {/if}
      {#if confirmStep}
        <p class="confirm-text">trust decides which content may flow here. Confirm the elevation?</p>
        <div class="actions">
          <button type="button" class="ghost" disabled={saving} onclick={() => (confirmStep = false)}>Back</button>
          <button type="submit" class="danger" disabled={saving}>{saving ? 'saving…' : 'Confirm & save'}</button>
        </div>
      {:else}
        <div class="actions">
          {#if embedRoleSelected}
            <button
              type="button"
              class="ghost equiv-btn"
              disabled={saving || equivRunning || baseUrl.trim() === ''}
              title="embed the canonical sample set on the local reference and this backend, compare the vector spaces"
              onclick={() => void runEquivTest()}
            >
              {equivRunning ? 'testing…' : 'cosine-test'}
            </button>
          {/if}
          <button type="button" class="ghost" disabled={saving} onclick={() => dialogEl?.close()}>Cancel</button>
          <button type="submit" disabled={saving}>{saving ? 'saving…' : mode === 'create' ? 'Create' : 'Save'}</button>
        </div>
      {/if}
    </footer>
  </form>
</Modal>

<style>
  form {
    display: flex;
    flex-direction: column;
    max-height: calc(100dvh - 4rem);
  }
  header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: var(--space-2) var(--space-3);
    border-bottom: 1px solid var(--border);
  }
  h2 {
    margin: 0;
    font-family: var(--font-mono);
    font-size: var(--fs-base);
    font-weight: var(--fw-semibold);
  }
  .x {
    background: transparent;
    border: none;
    color: var(--text-dim);
    font-size: var(--fs-xl);
    line-height: var(--lh-solid);
    cursor: pointer;
    padding: 0 var(--space-1);
  }
  .x:disabled {
    opacity: 0.4;
    cursor: not-allowed;
  }
  .body {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    padding: var(--space-3);
    overflow-y: auto;
  }
  .two {
    display: flex;
    gap: var(--space-3);
    flex-wrap: wrap;
  }
  .field {
    display: flex;
    flex-direction: column;
    gap: var(--space-1);
    flex: 1;
    min-width: 0;
  }
  .field.narrow {
    flex: 0 1 9rem;
  }
  .lbl {
    font-family: var(--font-mono);
    font-size: var(--label-size);
    letter-spacing: var(--label-tracking);
    text-transform: uppercase;
    color: var(--text-faint);
  }
  .field input,
  .field select {
    font-family: var(--font-mono);
    font-size: var(--fs-sm);
    padding: var(--space-1) var(--space-2);
    background: var(--surface-0);
    border: 1px solid var(--border-strong);
    border-radius: var(--radius);
    color: var(--text);
  }
  .field input:disabled,
  .field select:disabled {
    opacity: 0.55;
    cursor: not-allowed;
  }
  .hint {
    font-size: var(--fs-2xs);
    color: var(--text-faint);
  }
  .profiles {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2);
  }
  .pcheck {
    display: inline-flex;
    align-items: center;
    gap: var(--space-1);
    font-size: var(--fs-sm);
    color: var(--text-dim);
  }
  .pcheck input {
    accent-color: var(--accent);
  }
  footer {
    border-top: 1px solid var(--border);
    padding: var(--space-2) var(--space-3);
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
  }
  .confirm-text {
    margin: 0;
    font-size: var(--fs-sm);
    color: var(--warn);
  }
  .equiv {
    margin: 0;
    font-size: var(--fs-xs);
    font-family: var(--font-mono);
  }
  .equiv.ok {
    color: var(--ok);
  }
  .equiv.stale {
    color: var(--text-faint);
  }
  .equiv.fail {
    color: var(--danger);
  }
  .equiv-btn {
    margin-right: auto;
  }
  .actions {
    display: flex;
    justify-content: flex-end;
    gap: var(--space-2);
  }
  button.ghost {
    background: transparent;
  }
  button.danger {
    border-color: var(--danger);
    color: var(--danger);
  }
  .problem {
    margin: 0;
    font-size: var(--fs-xs);
    padding: var(--space-1) var(--space-2);
    border-radius: var(--radius);
    border: 1px solid;
  }
  .problem.error {
    color: var(--danger);
    border-color: var(--danger);
    background: var(--danger-dim);
  }
  .problem.warn {
    color: var(--warn);
    border-color: var(--warn);
    background: transparent;
  }
  code {
    font-family: var(--font-mono);
  }
</style>
