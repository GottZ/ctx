package blocktype

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/sharedbuild"
)

// Health values reported by Registry.Health for the /health field
// blocktype_registry (§4.3).
const (
	HealthOK              = "ok"
	HealthBuiltinFallback = "builtin-fallback"
)

// defaultRetryInterval is the boot-degradation retry cadence (§4.3 b).
const defaultRetryInterval = 30 * time.Second

// sqlstateUndefinedTable is PG's 42P01 — the pre-072 / test-DB boot class (a).
const sqlstateUndefinedTable = "42P01"

// Registry is the process singleton resolving type names to policies
// (pattern: config.Store). The base generation lives behind an atomic
// pointer — Snapshot is one atomic load, no lock on the hot path (Guard/
// Dream/RRF read it per operation at the 1M+ target scale).
//
// Tenant overlays (tier 2, decision D3) are LIVE since T12: on top of the base
// (_global) generation the Registry keeps a lazy per-tenant cache stamped with
// the base generation it derived from — the config.Store overlay pattern
// (config/store.go), field-for-field. SnapshotForTenant/SnapshotForRequest
// resolve `_global ∪ tenant` (the tenant row WINS on a name collision — D6:
// "Overlay gewinnt" v1, NO monotonic narrowing) and cache the result; a tenant
// with no own rows inherits the base pointer byte-for-byte (cheap cache, zero
// generation footprint — the default-tenant equivalence guarantee). A base
// Reload bumps baseGen and wipes the tenant cache; a tenant-scope registry
// write drops only that tenant's generation (InvalidateTenant, NOTIFY dispatch).
type Registry struct {
	base     atomic.Pointer[Set]
	degraded atomic.Bool

	// baseGen is a monotone counter bumped on every Reload (the base-swap). Each
	// tenantEntry records the baseGen it was built under; a read discards (and
	// rebuilds) any entry whose stamp is older than baseGen. This kills the
	// Reload-race poison (config/store.go §5.3 path B): a slow overlay build that
	// read the OLD base and finishes AFTER a Reload stamps a stale gen and is
	// rejected on the first read.
	baseGen atomic.Uint64

	// tenants maps tenantScope -> *tenantSlot behind an atomic.Pointer so a
	// Reload can wipe the whole cache with a single O(1) pointer swap (a fresh
	// empty map) without racing concurrent readers.
	tenants atomic.Pointer[sync.Map]

	// flight deduplicates concurrent MISS builds of one tenant generation. A
	// base Reload wipes the cache; under load every active tenant would
	// otherwise run a full buildTenantSet per concurrent request (LoadOrStore
	// dedups storage, not computation). A build is keyed by its tenant's slot
	// AND the stamps it starts from (flightKey): a read that starts after a
	// Reload or an InvalidateTenant starts a build of its own instead of
	// joining one that read the rows before them (issue #754). A build ends
	// sharedbuild.Linger after its last caller has left.
	flight sharedbuild.Group[*Set]

	// slotSeq numbers the tenant slots, so a flight key names one slot: a
	// Reload swaps in a new map, and an invalidation takes a slot out, and a
	// slot added after either must not share a build with the one before.
	slotSeq atomic.Uint64

	// pool is the connection pool used for lazy per-tenant overlay builds. It is
	// stored on the first Reload (Boot) and read atomically thereafter; nil (the
	// pre-Boot state) makes SnapshotForTenant fall back to the base generation —
	// the config.Store overlay==nil inert path.
	pool atomic.Pointer[pgxpool.Pool]

	// RetryInterval is the boot-degradation retry cadence. Default 30s;
	// tests shorten it BEFORE Boot (never after — Boot may already have
	// started the retry goroutine reading it).
	RetryInterval time.Duration

	// reloadMu serializes Reload (NOTIFY listener vs. boot retry loop): both
	// paths may fire concurrently after a psql heal; last full load wins and
	// each published Set is internally consistent either way, but serializing
	// keeps the ERROR/heal log sequence readable.
	reloadMu sync.Mutex

	// retryOnce ensures a single retry goroutine even if Boot were ever
	// called twice (it is called once in main; belt and braces).
	retryOnce sync.Once
}

// tenantSlot is one tenant's place in the tenant cache (config.Store's
// tenantSlot twin). id is unique in the registry; inval counts the tenant's
// invalidations; entry is the set last built for it.
//
// A slot lives in the map only while its tenant has a set or a build on the
// way to one. InvalidateTenant takes the slot out of the map, and a build that
// fails or panics takes its own slot out while no set is in it, so the map
// holds no slot for a tenant without a set. A build overtaken by an
// invalidation stores into a slot no later read finds; only a read that
// found the slot before it went out (one that overlapped the invalidation)
// can still look into it, and it sees the count moved and rebuilds.
type tenantSlot struct {
	id    uint64
	inval atomic.Uint64
	entry atomic.Pointer[tenantEntry]
}

// tenantEntry is a cached tenant set stamped with what its build read before
// it read the tenant's rows: the baseGen and the slot's inval. It is current
// while both still hold. A build that a Reload or a type write of the tenant
// (through InvalidateTenant) overtook carries an older stamp, so it is
// rebuilt rather than served. The entry used to carry the baseGen alone, and
// InvalidateTenant only deleted it: a build that read the rows before the
// write stored its set after the delete with a baseGen that was still
// current, and it answered every read until the next invalidation of the
// tenant or the next Reload (issue #754, the cache config.Store had before
// #752).
type tenantEntry struct {
	set   *Set
	gen   uint64
	inval uint64
}

// current answers the slot's set while its stamps hold under gen, and nil
// when there is none or a Reload or an invalidation overtook it.
func (sl *tenantSlot) current(gen uint64) *Set {
	if e := sl.entry.Load(); e != nil && e.gen == gen && e.inval == sl.inval.Load() {
		return e.set
	}
	return nil
}

// slot returns tenantScope's slot in m, adding an empty one.
func (r *Registry) slot(m *sync.Map, tenantScope string) *tenantSlot {
	if v, ok := m.Load(tenantScope); ok {
		return v.(*tenantSlot)
	}
	v, _ := m.LoadOrStore(tenantScope, &tenantSlot{id: r.slotSeq.Add(1)})
	return v.(*tenantSlot)
}

// flightKey names a build by its slot and the stamps it starts from.
func flightKey(sl *tenantSlot, gen, inval uint64) string {
	return strconv.FormatUint(sl.id, 10) + "/" + strconv.FormatUint(gen, 10) + "/" + strconv.FormatUint(inval, 10)
}

// requestScopeHook extracts the authenticated tenant scope from a request
// context. The design has SnapshotForRequest read the scope from the auth
// context, but that accessor lives in the handler package, which imports
// blocktype — calling it here would be an import cycle. The handler layer
// registers a cycle-free wrapper at boot via SetRequestScopeHook (the
// config.Store.SetRequestScopeHook twin). While the hook is nil (single-tenant
// operation, or before the boot wiring runs) SnapshotForRequest returns the
// base generation.
var requestScopeHook func(context.Context) string

// SetRequestScopeHook installs the request→tenant-scope resolver. It is wired
// ONCE at boot (cmd/ctxd), before any HTTP goroutine runs, so the happens-before
// of boot sequencing covers the unsynchronized write — the exact twin of
// config.SetRequestScopeHook.
func SetRequestScopeHook(h func(context.Context) string) { requestScopeHook = h }

func requestScope(ctx context.Context) string {
	if requestScopeHook == nil {
		return ""
	}
	return requestScopeHook(ctx)
}

// NewRegistry returns a registry serving the compiled-in builtin set — the
// fail-safe floor that makes every consumer deployable BEFORE migration 072
// (pausability invariant, §4.1).
func NewRegistry() *Registry {
	r := &Registry{RetryInterval: defaultRetryInterval}
	r.base.Store(builtinSet())
	r.tenants.Store(&sync.Map{})
	return r
}

// Snapshot returns the current base (_global) generation.
func (r *Registry) Snapshot() *Set { return r.base.Load() }

// SnapshotForRequest returns the tenant-resolved generation for the request's
// authenticated tenant. The tenant scope is derived INTERNALLY from the request
// context (never from a caller argument), so a caller cannot point a request at
// a foreign tenant. While the request-scope hook is unset or the pool is nil it
// returns the base generation (config.Store.SnapshotForRequest twin).
func (r *Registry) SnapshotForRequest(ctx context.Context) *Set {
	return r.snapshotForScope(ctx, requestScope(ctx))
}

// SnapshotForTenant returns the tenant-resolved generation for an explicit
// scope. It is for BACKGROUND iteration over the authoritative tenant list
// (dream/digest per-tenant loops) ONLY, never from request input — the
// background has no auth context, so the scope is passed explicitly and the
// reserved-prefix guard is the last defense. Request handlers use
// SnapshotForRequest.
func (r *Registry) SnapshotForTenant(ctx context.Context, scope string) *Set {
	return r.snapshotForScope(ctx, scope)
}

// snapshotForScope resolves the effective *Set for tenantScope: base ∪ tenant
// (tenant wins, D6). It is the config.Store.snapshotForScope twin — a lazy,
// generation-stamped, single-flighted per-tenant cache.
func (r *Registry) snapshotForScope(ctx context.Context, tenantScope string) *Set {
	base := r.base.Load()
	pool := r.pool.Load()
	// Fail-safe to base: no pool (pre-Boot / single-tenant), empty scope
	// (unresolved), or reserved scope (_global / _-prefixed) never earns a
	// tenant generation.
	if pool == nil || tenantScope == "" || strings.HasPrefix(tenantScope, "_") {
		return base
	}
	gen := r.baseGen.Load()
	if v, ok := r.tenants.Load().Load(tenantScope); ok {
		if set := v.(*tenantSlot).current(gen); set != nil {
			return set // hit: current generation
		}
		// none, or stale (a Reload or an invalidation overtook it): rebuild
	}
	// The slot first, then the stamps, all before the build reads anything
	// (config.Store.snapshotForScope, same order and reasons). The slot first:
	// Reload swaps the map last, so a build whose slot is in the current map
	// reads a baseGen and a base at least as new as the ones that map came
	// with. baseGen BEFORE the base pointer: Reload publishes the new base and
	// only THEN bumps baseGen, so a build that observed the new base can never
	// carry a stamp that still looks current. The slot's inval before the
	// build reads the rows: InvalidateTenant runs after the write committed,
	// so a build that read the count it left reads the written rows.
	m := r.tenants.Load()
	sl := r.slot(m, tenantScope)
	g := r.baseGen.Load()
	b := r.base.Load()
	k := sl.inval.Load()
	// The build does not end with the caller that started it, and a caller
	// whose ctx ends first answers with the base alone (config.Store, same
	// reason).
	set, err := r.flight.Do(ctx, tenantScope+" "+flightKey(sl, g, k), func(ctx context.Context) (*Set, error) {
		// A build that leaves no set in its slot (it failed, panicked or was
		// overtaken) does not keep the slot (tenantSlot); an overtaken
		// build's slot is out of the map already or in a map a Reload swapped
		// out, and then this does nothing.
		defer func() {
			if sl.entry.Load() == nil {
				m.CompareAndDelete(tenantScope, sl)
			}
		}()
		if e := sl.entry.Load(); e != nil && e.gen == g && e.inval == k {
			return e.set, nil // another flight built it while we queued
		}
		set, err := buildTenant(r, ctx, b, pool, tenantScope)
		if err != nil {
			return nil, err
		}
		// Published only while no Reload or invalidation has overtaken the
		// build. One that lands between this check and the store has swapped
		// the map or taken the slot out of it: the entry lands where no later
		// read looks and keeps the stamps the build started from. The set
		// answers the callers of this flight either way: each of them took
		// this slot and read these stamps, so each started before what
		// overtook it.
		if r.baseGen.Load() == g && sl.inval.Load() == k {
			if publishHook != nil {
				publishHook(tenantScope)
			}
			sl.entry.Store(&tenantEntry{set: set, gen: g, inval: k})
		}
		return set, nil
	})
	// Fail-safe, self-healing: a build error yields the base generation and is
	// NOT cached, so the next access retries. LOUD (GA7): silently serving base
	// would mask a poisoned tenant overlay — e.g. a pre-existing row that the
	// GA6 reservedGraphClasses guard now rejects on load (M105 preflights the
	// deploy, but psql can still plant one afterwards).
	if err != nil || set == nil {
		if err != nil && ctx.Err() == nil { // an ended caller has not seen the build fail
			slog.Warn("blocktype: tenant set build failed — serving base (self-healing, retried on next access)",
				"tenant", tenantScope, "err", err)
		}
		return base
	}
	return set
}

// buildTenant is the build of a tenant's set; a package var as a test seam
// (the cache's own tests build without a database). buildTenantSet in
// production.
var buildTenant = (*Registry).buildTenantSet

// publishHook runs in a build between its check of the stamps and its store
// of the entry: a test seam for an invalidation or a Reload in that window
// (issue #754); nil in production.
var publishHook func(tenantScope string)

// thresholdsModelCol reads a registry row's stamp: the embedding model its
// guard thresholds were set under (metadata.embed_model, migration 202;
// GuardPolicy.ThresholdsModel). In metadata, not in config: an older binary
// decodes config strictly and would refuse a key it does not know. The
// column exists on every schema since the baseline; empty = no stamp.
const thresholdsModelCol = `COALESCE(metadata->>'embed_model', '')`

// buildTenantSet resolves the effective per-tenant *Set: the base policies with
// the tenant's own context_block_types rows merged over them (D6 — the tenant
// row WINS on a name collision; NO monotonic narrowing in v1). A tenant with no
// own rows inherits the base pointer unchanged (settings.TenantOverlay pattern:
// the common "tenant without own types" case adds one cache pointer, not a full
// generation). A DecodePolicy failure on a tenant row fails the whole build so
// the caller falls back to base (fail-safe, self-healing) — never a partial set.
func (r *Registry) buildTenantSet(ctx context.Context, base *Set, pool *pgxpool.Pool, scope string) (*Set, error) {
	rows, err := pool.Query(ctx,
		`SELECT name, scope, builtin, is_default, config, `+thresholdsModelCol+`
		   FROM context_block_types
		  WHERE scope = $1
		  ORDER BY name`, scope)
	if err != nil {
		return nil, fmt.Errorf("blocktype: load tenant registry rows (%s): %w", scope, err)
	}
	defer rows.Close()

	var tenantPolicies []Policy
	// The tenant rows are measured against the COMPILED definitions, not the
	// '_global' row (issue #565): a '_global' row that lost the mark is no
	// reason to stay silent about a tenant row without it.
	compiled := make(map[string]Policy)
	for _, b := range builtinPolicies() {
		compiled[b.Name] = b
	}
	for rows.Next() {
		var (
			name, sc           string
			builtin, isDefault bool
			rawConfig          []byte
			thresholdsModel    string
		)
		if err := rows.Scan(&name, &sc, &builtin, &isDefault, &rawConfig, &thresholdsModel); err != nil {
			return nil, fmt.Errorf("blocktype: scan tenant registry row: %w", err)
		}
		p, err := DecodePolicy(name, sc, builtin, isDefault, rawConfig)
		if err != nil {
			return nil, err // corrupt tenant row: caller falls back to base
		}
		p.Guard.ThresholdsModel = thresholdsModel
		warnWorkflowForgeMap(p)
		tenantPolicies = append(tenantPolicies, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("blocktype: iterate tenant registry rows: %w", err)
	}
	if len(tenantPolicies) == 0 {
		return base, nil // tenant inherits base unchanged (same pointer, cheap cache)
	}

	// D6: Overlay gewinnt (v1) — tenant rows overwrite the base policy of the
	// same name. Alternative D6 (monotonic narrowing: a tenant may only VERENGEN
	// a _global retrieval.policy, never anheben) is a named open decision; the
	// T12 Semantik-Fixier-Probe pins THIS semantic so a later flip is a visible,
	// deliberate break.
	merged := make(map[string]Policy, len(base.policies)+len(tenantPolicies))
	for n, p := range base.policies {
		merged[n] = p
	}
	tenantDefault := ""
	for _, tp := range tenantPolicies {
		merged[tp.Name] = tp
		if tp.IsDefault {
			tenantDefault = tp.Name
		}
	}
	// Exactly one default (NewSet rejects 0 or 2): a tenant-declared default
	// wins and clears the base default flag on every other name. The per-scope
	// partial unique index guarantees ≤1 default WITHIN each scope; the merge of
	// two scopes is the only place a second default can appear.
	if tenantDefault != "" {
		for n, p := range merged {
			if n != tenantDefault && p.IsDefault {
				p.IsDefault = false
				merged[n] = p
			}
		}
	}

	names := make([]string, 0, len(merged))
	for n := range merged {
		names = append(names, n)
	}
	sort.Strings(names)
	policies := make([]Policy, 0, len(merged))
	for _, n := range names {
		policies = append(policies, merged[n])
	}
	set, err := NewSet(policies)
	if err != nil {
		return nil, err
	}
	// Only a set that is served speaks about its rows: a build that fails
	// serves the base instead and is retried on the next read, and a WARN
	// from it would name a row nobody is served — once per request.
	for _, tp := range tenantPolicies {
		warnUntrustedDropped(tp, compiled)
	}
	return set, nil
}

// warnWorkflowForgeMap logs a stored type whose forge_state_map contradicts
// its terminal set (WorkflowForgeMapViolation, issue #491). The row loads:
// the write paths refuse such a config, and a row stored before they did, or
// written past them, must not fail a reload or a tenant's set.
func warnWorkflowForgeMap(p Policy) {
	if msg := WorkflowForgeMapViolation(p); msg != "" {
		slog.Warn("blocktype: stored type has a workflow.forge_state_map that contradicts its terminal set — loaded as stored; the forge sync reopens or closes issues by it until the row is fixed",
			"name", p.Name, "scope", p.Scope, "violation", msg)
	}
}

// warnUntrustedDropped logs a WARN when a builtin type's name is served from a
// row without the untrusted mark its compiled-in definition carries (#289
// review). Any row: an operator's own (builtin=false) wins over the seed, which
// inserts with ON CONFLICT DO NOTHING; the builtin row itself lost the mark
// when type-update or PUT /api/types wrote a config that left it out before
// those merged an update over the stored config (issue #565), or loses it when
// an update names it false or null. A tenant row (buildTenantSet, issue #565)
// is served to its tenant over the '_global' one: a tenant type created under
// the name before the builtin shipped, or a row written past the narrowing
// gate. Either way the blocks of that type reach every read surface of that
// reader without the foreign-text frame. Once per Reload and name for the
// '_global' row; once per build of a tenant's set that is served — after a
// Reload or the tenant's invalidation, on the tenant's next read, never per
// request — and name for a tenant row. The row is served as stored.
func warnUntrustedDropped(p Policy, compiled map[string]Policy) {
	b, ok := compiled[p.Name]
	if !ok || !b.Retrieval.Untrusted || p.Retrieval.Untrusted {
		return
	}
	slog.Warn("blocktype: a registry row serves a builtin type without its untrusted mark — its blocks are read without the foreign-text frame until the row sets retrieval.untrusted",
		"name", p.Name, "scope", p.Scope, "builtin_row", p.Builtin)
}

// InvalidateTenant drops exactly one tenant's cached generation; the next
// SnapshotForRequest/SnapshotForTenant for that scope rebuilds it lazily. Called
// by the NOTIFY listener dispatch on a tenant-scope registry write
// (events/listener.go — the branch wired since T3), after the write committed.
// It takes the tenant's slot out of the map, then counts the invalidation in
// it: a build that read the rows before the write stores into a slot no later
// read finds, and a read that found the slot before sees the count moved past
// the build's stamp (tenantEntry). A tenant without a slot has no set and no
// build that has read its stamps; the next build reads the rows after this
// call.
func (r *Registry) InvalidateTenant(scope string) {
	m := r.tenants.Load()
	if m == nil {
		return
	}
	if v, ok := m.LoadAndDelete(scope); ok {
		sl := v.(*tenantSlot)
		sl.inval.Add(1)
		sl.entry.Store(nil)
	}
}

// Health reports the boot-degradation state for the /health field
// blocktype_registry: "ok" or "builtin-fallback" (§4.3 b).
func (r *Registry) Health() string {
	if r.degraded.Load() {
		return HealthBuiltinFallback
	}
	return HealthOK
}

// Boot runs the initial reload with the §4.3 error-class split. Never fatal —
// but the degradation DIRECTION is not neutral (§5.6): the builtin fallback
// REVERTS operator visibility narrowings (excluded → full-pass = fail-open),
// so class (b) is loud and self-healing instead of settings.Bootstrap's
// silent "never fatal":
//
//	(a) SQLSTATE 42P01 (table missing: pre-072 boot, test DB) ⇒ WARN, builtin
//	    stays — byte-identical to today, fail-safe.
//	(b) table EXISTS but the reload fails (corrupt row after a psql edit, DB
//	    hiccup) ⇒ ERROR + Health()=builtin-fallback + retry loop (RetryInterval
//	    cadence) until the first success. A successful NOTIFY-path Reload
//	    heals the state too; the retry loop then exits.
func (r *Registry) Boot(ctx context.Context, pool *pgxpool.Pool) {
	err := r.Reload(ctx, pool)
	if err == nil {
		slog.Info("blocktype: registry loaded", "types", len(r.Snapshot().Names()))
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == sqlstateUndefinedTable {
		slog.Warn("blocktype: registry table missing (pre-072 schema) — builtin set active", "error", err)
		return
	}
	slog.Error("blocktype: boot reload failed — builtin fallback active, retrying",
		"error", err, "retry_interval", r.RetryInterval)
	r.degraded.Store(true)
	r.retryOnce.Do(func() { go r.retryLoop(ctx, pool) })
}

// retryLoop re-attempts the reload until it succeeds, the registry is healed
// by another path (NOTIFY reload), or ctx ends. Each failure stays loud —
// a degraded visibility policy must not fade into the log noise.
func (r *Registry) retryLoop(ctx context.Context, pool *pgxpool.Pool) {
	ticker := time.NewTicker(r.RetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !r.degraded.Load() {
				return // healed via the NOTIFY path
			}
			if err := r.Reload(ctx, pool); err != nil {
				slog.Error("blocktype: retry reload failed — builtin fallback stays active", "error", err)
				continue
			}
			return // Reload cleared the degraded state
		}
	}
}

// Reload loads the _global registry rows, MERGES them over the compiled-in
// builtin set and atomically publishes the result, then runs the orphan
// sweep. On error the previous snapshot stays active and the caller decides
// the log level (boot: error-class split; listener: WARN).
//
// Merge, not replace (§4.1 R1 blackout guard): the four builtin names are
// resolvable BY CONSTRUCTION — a builtin row deleted past the Go delete
// guard (psql) leaves the compiled-in default config active (= today's
// behaviour) plus an ERROR log, instead of allowlist-hiding the entire
// knowledge corpus (1M+ blocks at target scale) until manual restoration.
func (r *Registry) Reload(ctx context.Context, pool *pgxpool.Pool) error {
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()

	// Store the pool for lazy per-tenant overlay builds. Set BEFORE the query so
	// a class-(b) boot error still leaves SnapshotForTenant able to build once
	// the DB heals — idempotent across the boot/NOTIFY/retry callers.
	r.pool.Store(pool)

	rows, err := pool.Query(ctx,
		`SELECT name, scope, builtin, is_default, config, `+thresholdsModelCol+`
		   FROM context_block_types
		  WHERE scope = $1
		  ORDER BY name`, globalScope)
	if err != nil {
		return fmt.Errorf("blocktype: load registry rows: %w", err)
	}
	defer rows.Close()

	merged := make(map[string]Policy)
	compiled := make(map[string]Policy)
	for _, b := range builtinPolicies() {
		merged[b.Name] = b
		compiled[b.Name] = b
	}
	seen := make(map[string]bool)
	for rows.Next() {
		var (
			name, scope        string
			builtin, isDefault bool
			rawConfig          []byte
			thresholdsModel    string
		)
		if err := rows.Scan(&name, &scope, &builtin, &isDefault, &rawConfig, &thresholdsModel); err != nil {
			return fmt.Errorf("blocktype: scan registry row: %w", err)
		}
		p, err := DecodePolicy(name, scope, builtin, isDefault, rawConfig)
		if err != nil {
			return err // corrupt row: whole reload fails, previous snapshot stays
		}
		p.Guard.ThresholdsModel = thresholdsModel
		warnWorkflowForgeMap(p)
		warnUntrustedDropped(p, compiled)
		merged[p.Name] = p
		seen[p.Name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("blocktype: iterate registry rows: %w", err)
	}
	for _, b := range builtinPolicies() {
		if !seen[b.Name] {
			// Loud, not silent: the row was removed past the Go delete guard.
			// The compiled-in default keeps the name resolvable (no corpus
			// blackout under allowlist semantics), but the operator must see it.
			slog.Error("blocktype: builtin row missing from table — compiled-in default stays active", "name", b.Name)
		}
	}

	policies := make([]Policy, 0, len(merged))
	names := make([]string, 0, len(merged))
	for n := range merged {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		policies = append(policies, merged[n])
	}
	set, err := NewSet(policies)
	if err != nil {
		return err
	}

	r.publishBase(set)
	if r.degraded.Swap(false) {
		slog.Info("blocktype: registry healed — DB config active, degraded state cleared")
	}
	r.sweepOrphans(ctx, pool, set)
	return nil
}

// publishBase publishes a new base, THEN bumps the generation, THEN wipes the
// tenant cache (config.Store.Replace order): every tenant generation derives
// from the base, so a new base makes all derivations stale. The wipe is O(1)
// (pointer swap to a fresh map); rebuilds happen lazily on the next
// per-tenant access. The gen bump AFTER the base swap upholds the read-order
// invariant in snapshotForScope (read gen before base).
func (r *Registry) publishBase(set *Set) {
	r.base.Store(set)
	r.baseGen.Add(1)
	r.tenants.Store(&sync.Map{})
}

// sweepOrphans WARNs for every type_name on context_blocks that the freshly
// published set does not carry (§5.1 a). The query-path WARN cannot exist —
// the SQL allowlist filters unknown types before Go sees the row — so the
// sweep after each successful reload (boot + NOTIFY + retry) is the
// observability emitter. The scan rides the 035 partial index
// (WHERE type_name != 'knowledge'; knowledge is always registered via the
// merge). Sweep errors degrade to WARN — observability must not fail an
// otherwise successful reload.
func (r *Registry) sweepOrphans(ctx context.Context, pool *pgxpool.Pool, set *Set) {
	rows, err := pool.Query(ctx,
		`SELECT DISTINCT type_name FROM context_blocks WHERE type_name <> 'knowledge'`)
	if err != nil {
		slog.Warn("blocktype: orphan sweep query failed", "error", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			slog.Warn("blocktype: orphan sweep scan failed", "error", err)
			return
		}
		if _, ok := set.Resolve(name); !ok {
			slog.Warn("blocktype: orphan type on blocks — blocks of this type are invisible until the type is registered",
				"type_name", name)
		}
	}
	if err := rows.Err(); err != nil {
		slog.Warn("blocktype: orphan sweep iteration failed", "error", err)
	}
}
