package config

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GottZ/ctx/internal/sharedbuild"
)

// Store publishes the current Config generation via atomic pointer swap.
// Snapshot is a single load instruction — no lock, no cache-line bouncing on
// the hot path — and a snapshot is frozen for the whole operation by
// construction: a torn read mixing host of generation A with the API key of
// generation B is impossible (unlike the package-var tuples it replaces).
//
// Multi-tenant (MT 06-C1): on top of the base (_global) generation the Store
// keeps a lazy per-tenant cache. SnapshotForRequest/SnapshotForTenant return a
// tenant-resolved generation built by the injected overlay; while overlay is
// nil (single-tenant operation) they return the base generation byte-for-byte
// — so the cache is inert and the server is functionally identical until a
// later wave injects the overlay and wires the call sites.
type Store struct {
	p atomic.Pointer[Config] // base (_global) generation; Snapshot()/SnapshotFor* fall back here

	// baseGen is a monotone counter bumped on every Replace. Each tenantEntry
	// records the baseGen it was built under; a read discards (and rebuilds) any
	// entry whose stamp is older than baseGen. This kills the Replace-race
	// poison (§5.3 path B): a slow overlay build that read the OLD base and
	// finishes AFTER a Replace stamps a stale gen and is rejected on first read.
	baseGen atomic.Uint64

	// tenants maps tenantScope -> *tenantSlot. It is held behind an
	// atomic.Pointer so Replace can wipe the whole cache with a single O(1)
	// pointer swap (a fresh empty map) without racing concurrent readers — a
	// plain sync.Map value cannot be reassigned safely under concurrency.
	tenants atomic.Pointer[sync.Map]

	// flight deduplicates concurrent MISS builds of the same tenantScope. A
	// _global Replace wipes the cache; under load that means every active tenant
	// rebuilds on its next request, and each rebuild is a full config.Build —
	// without single-flight, M concurrent requests for one tenant would run the
	// build M times (LoadOrStore dedups storage, not computation). A build is
	// keyed by its scope's slot AND the stamps it starts from (flightKey): a
	// read that starts after a Replace or an InvalidateTenant starts a build of
	// its own instead of joining one that read the rows before them. A build
	// ends with its last caller, not with the one that started it.
	flight sharedbuild.Group[*Config]

	// slotSeq numbers the tenant slots, so a flight key names one slot: a
	// Replace swaps in a new map whose slots count invalidations from 0 again,
	// and a slot of the new map must not share a build with the slot of the
	// same scope in the old one.
	slotSeq atomic.Uint64

	// overlay builds the effective per-tenant Config from the base generation.
	// Implemented in a higher layer (DB + resolver) and injected post-boot by a
	// later wave; nil means single-tenant operation (SnapshotFor* == Snapshot()).
	overlay TenantOverlay

	// reloadLock serializes the rebuilds of the base generation from the
	// database (LockReload, settings.Reload): a semaphore of one, so a waiter
	// can give up with its context. Made on first use (reloadLockOnce), so a
	// Store not built by NewStore locks like the zero sync.Mutex it replaces.
	reloadLock     chan struct{}
	reloadLockOnce sync.Once
}

// LockReload takes the store's reload lock and returns its release. A reload
// reads the override rows, builds the config and publishes it (Replace); two
// that interleave could publish the older read last — a reload that read the
// cosine-scale rows bound to the model a swap left, overtaken by the reload
// the swap's NOTIFY started, brought that model's value back until the next
// reload (issue #651, point 13). Held across the read, the build and the
// publish, it makes the reload that publishes last the one that read last.
//
// The wait ends with ctx: it answers ctx's error and takes no lock (issue
// #660, point 5). A settings write's follow-up reload is bounded (10 s, inside
// the shutdown's drain), and the reload it waits for may be the listener's,
// whose context lives as long as the process — held by a table lock on its
// read of the rows, it kept the follow-up past its bound.
func (s *Store) LockReload(ctx context.Context) (unlock func(), err error) {
	s.reloadLockOnce.Do(func() { s.reloadLock = make(chan struct{}, 1) })
	select {
	case s.reloadLock <- struct{}{}:
		return func() { <-s.reloadLock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TenantOverlay builds the effective per-tenant Config for tenantScope from the
// base generation. It is a FULL second build pass (base rows + tenant rows,
// precedence tenant > global), not a key-patch on a finished *Config. A nil
// return or error means "no tenant generation" — the caller falls back to base
// and does not cache, so the next access retries (fail-safe, self-healing).
type TenantOverlay func(ctx context.Context, base *Config, tenantScope string) (*Config, error)

// tenantSlot is one scope's place in the tenant cache. id is unique in the
// store; inval counts the scope's invalidations (InvalidateTenant); entry is
// the generation last built for it, nil after an invalidation.
//
// A slot lives in the map only while its scope has a generation or a build
// on the way to one (issue #754). InvalidateTenant takes the slot out of the
// map, and a build that caches nothing (failed, declined or panicked) takes
// its slot out when no generation is in it: the map holds no slot for a
// scope that has none, however many scopes are invalidated or fail between
// two Replaces. A build overtaken by an invalidation stores into a slot no
// later read finds, so it cannot displace the generation a later read
// built. The next read of the scope adds a fresh slot with a new id. Only a
// read that found the old slot before it went out (a read that overlapped
// the invalidation) can still look into it; it sees the count moved and
// rebuilds rather than take what an overtaken build stored there.
type tenantSlot struct {
	id    uint64
	inval atomic.Uint64
	entry atomic.Pointer[tenantEntry]
}

// tenantEntry is a cached tenant generation stamped with what its build read
// before it read the settings rows: the baseGen and the slot's inval. It is
// current while both still hold. A build that a Replace (baseGen) or a
// settings write of the scope (inval, through InvalidateTenant) overtook
// carries an older stamp, so it is rebuilt rather than served: InvalidateTenant
// alone used to delete the entry, and a build that had read the rows before
// the write stored its generation after the delete with a baseGen that was
// still current (issue #749).
type tenantEntry struct {
	cfg   *Config
	gen   uint64
	inval uint64
}

// slot returns tenantScope's slot in m, adding an empty one.
func (s *Store) slot(m *sync.Map, tenantScope string) *tenantSlot {
	if v, ok := m.Load(tenantScope); ok {
		return v.(*tenantSlot)
	}
	v, _ := m.LoadOrStore(tenantScope, &tenantSlot{id: s.slotSeq.Add(1)})
	return v.(*tenantSlot)
}

// flightKey names a build by its slot and the stamps it starts from.
func flightKey(sl *tenantSlot, gen, inval uint64) string {
	return strconv.FormatUint(sl.id, 10) + "/" + strconv.FormatUint(gen, 10) + "/" + strconv.FormatUint(inval, 10)
}

// requestScopeHook extracts the authenticated tenant scope from a request
// context. The design has SnapshotForRequest read the scope from
// AuthResultFromContext, but that accessor lives in the handler package, which
// imports config — calling it here would be an import cycle. The handler layer
// instead registers a cycle-free wrapper at boot via SetRequestScopeHook (MT
// 06-C5). While the hook is nil (single-tenant operation, or before the boot
// wiring runs) SnapshotForRequest returns the base generation.
var requestScopeHook func(context.Context) string

// SetRequestScopeHook installs the request→tenant-scope resolver (MT 06-C5).
// It is the package-level twin of (*Store).SetOverlay: config cannot import the
// handler package (import cycle), so the handler layer supplies the cycle-free
// wrapper around AuthResultFromContext and main wires it at boot. Like the
// overlay it is set ONCE at boot, before any HTTP goroutine runs, so the
// happens-before of boot sequencing covers the unsynchronized write — no HTTP
// request (the only caller of SnapshotForRequest) is served before the router
// is built. A nil hook (the pre-C5 / single-tenant state) leaves
// SnapshotForRequest on the base generation.
func SetRequestScopeHook(h func(context.Context) string) {
	requestScopeHook = h
}

func requestScope(ctx context.Context) string {
	if requestScopeHook == nil {
		return ""
	}
	return requestScopeHook(ctx)
}

// NewStore publishes the initial generation. c must have passed Validate
// (main aborts on HasErrors before constructing the store).
func NewStore(c *Config) *Store {
	s := &Store{}
	s.p.Store(c)
	s.tenants.Store(&sync.Map{})
	return s
}

// SetOverlay installs the per-tenant overlay builder (MT 06-C3). It MUST be
// called at boot, before the store is shared with the scheduler and HTTP
// goroutines — the field is written without synchronization, relying on the
// happens-before of boot sequencing (server + scheduler start afterwards). It
// is the wiring main (a separate package) needs: the overlay field is
// unexported, so it cannot set it directly. While the overlay stays nil (the
// pre-C3 state) SnapshotForRequest/SnapshotForTenant return the base generation.
func (s *Store) SetOverlay(o TenantOverlay) {
	s.overlay = o
}

// Snapshot returns the current base generation. Callers take ONE snapshot per
// operation (request, dream cycle, daily iteration, digest run) and pass
// values down as parameters. The returned Config is immutable — updates go
// through copy-on-write + Replace.
func (s *Store) Snapshot() *Config {
	return s.p.Load()
}

// SnapshotForRequest returns the tenant-resolved generation for the request's
// authenticated tenant. The tenant scope is derived INTERNALLY from the request
// context (never from a caller argument), so a caller cannot point a request at
// a foreign tenant — the tenant origin is bound to the authenticated context by
// construction. While the request-scope hook is unset or the overlay is nil it
// returns the base generation.
func (s *Store) SnapshotForRequest(ctx context.Context) *Config {
	cfg, _ := s.snapshotForScope(ctx, requestScope(ctx))
	return cfg
}

// SnapshotForTenant returns the tenant-resolved generation for an explicit
// scope. It is for BACKGROUND iteration over the authoritative tenant list
// (Achse 01) ONLY, never from request input — the background has no AuthResult,
// so the scope is passed explicitly and the reserved-prefix guard is the last
// defense. Request handlers must use SnapshotForRequest. The one exception is
// the settings API's ?scope=, once the caller is found to administer the
// tenant that owns the scope (handler.SettingsHandler.level).
func (s *Store) SnapshotForTenant(ctx context.Context, tenantScope string) *Config {
	cfg, _ := s.snapshotForScope(ctx, tenantScope)
	return cfg
}

// CurrentForTenant is SnapshotForTenant where that takes no build: the cached
// generation of tenantScope while nothing overtook it, or the base for a scope
// that never has one of its own (no overlay, an empty or a reserved scope).
// current is false, and cfg nil, when the generation would have to be built. A
// caller that asks often whether a generation it holds is still the one in
// force asks here first. Same scope rule as SnapshotForTenant.
func (s *Store) CurrentForTenant(tenantScope string) (cfg *Config, current bool) {
	cfg, _, current = s.cached(s.p.Load(), tenantScope)
	return cfg, current
}

// SnapshotForTenantResolved is SnapshotForTenant that also says where the
// generation came from. resolved is true when the overlay answered for
// tenantScope (a cached or a fresh build; the generation can be the base
// itself, the overlay's answer for a tenant without rows of its own) and
// false when the base answered in its place: no overlay, an empty or reserved
// scope, or a build that failed or was declined. Both come from the one call,
// so a Replace between two reads cannot make a fallback look like a tenant
// generation (comparing the result with a base read at another time can).
// Same scope rule as SnapshotForTenant: never a scope from request input.
//
// ctx bounds the caller's wait and not the build (issue #372, part 4). A
// cached generation answers at once. A generation that has to be built is
// built once for every caller that asks for it meanwhile (single-flight; a
// caller that starts after a Replace or an invalidation of the scope starts a
// build of its own), on a context of its own: detached from ctx and ended
// after resolvedBuildTimeout. When ctx ends first the call answers with the
// base and false, as for a failed build, and the build goes on: its generation
// is cached for the next call unless a Replace or an invalidation of the
// scope overtook it, and no other waiter loses it to this caller's
// deadline. (A build that SnapshotForRequest or SnapshotForTenant started
// ends with its last caller; a caller here that joins it shares its outcome,
// and keeps it running for the time it waits.) The caller that waited without
// its own deadline held a request path that has a budget
// (embed_backfill.sync_budget) for the whole build.
func (s *Store) SnapshotForTenantResolved(ctx context.Context, tenantScope string) (cfg *Config, resolved bool) {
	base := s.p.Load()
	if cfg, resolved, ok := s.cached(base, tenantScope); ok {
		return cfg, resolved
	}
	type answer struct {
		cfg      *Config
		resolved bool
		panicked any
	}
	done := make(chan answer, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				// Logged here as well: a caller whose ctx has ended no
				// longer waits to raise it.
				slog.Error("config: tenant generation build panicked", "tenant", tenantScope, "panic", p)
				done <- answer{panicked: p}
			}
		}()
		buildCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolvedBuildTimeout)
		defer cancel()
		cfg, resolved := s.snapshotForScope(buildCtx, tenantScope)
		done <- answer{cfg: cfg, resolved: resolved}
	}()
	select {
	case a := <-done:
		if a.panicked != nil {
			// The overlay panicked: raised in the caller, as single-flight
			// raises it in the caller that runs the build.
			panic(a.panicked)
		}
		return a.cfg, a.resolved
	case <-ctx.Done():
		return base, false
	}
}

// resolvedBuildTimeout bounds how long SnapshotForTenantResolved waits for a
// tenant generation build, counted from the call, whether its own caller has
// left by then or not. A build that others still wait for goes on past it.
const resolvedBuildTimeout = 5 * time.Second

// cached answers for tenantScope without a build: the base and false for a
// scope that never gets a tenant generation (no overlay, an empty or a
// reserved scope), or a current cache entry and true. ok is false when the
// generation has to be built.
func (s *Store) cached(base *Config, tenantScope string) (cfg *Config, resolved, ok bool) {
	// Fail-safe to base: no overlay (single-tenant), empty scope (unresolved),
	// or reserved scope (_global / _-prefixed) never gets a tenant generation.
	if s.overlay == nil || tenantScope == "" || strings.HasPrefix(tenantScope, "_") {
		return base, false, true
	}
	gen := s.baseGen.Load()
	if v, ok := s.tenants.Load().Load(tenantScope); ok {
		if cfg := v.(*tenantSlot).current(gen); cfg != nil {
			return cfg, true, true // hit: current generation
		}
		// none, or stale (a Replace or an invalidation overtook it): rebuild
	}
	return nil, false, false
}

// current answers the slot's generation while its stamps hold under gen, and
// nil when there is none or a Replace or an invalidation overtook it.
func (sl *tenantSlot) current(gen uint64) *Config {
	if e := sl.entry.Load(); e != nil && e.gen == gen && e.inval == sl.inval.Load() {
		return e.cfg
	}
	return nil
}

// publishHook runs in a build between its check of the stamps and its store
// of the entry: a test seam for an invalidation or a Replace in that window
// (issue #754); nil in production.
var publishHook func(tenantScope string)

func (s *Store) snapshotForScope(ctx context.Context, tenantScope string) (*Config, bool) {
	base := s.p.Load()
	if cfg, resolved, ok := s.cached(base, tenantScope); ok {
		return cfg, resolved
	}
	// The slot first, then the stamps, all before the build reads anything.
	// The slot first: Replace swaps the map last, so a build whose slot is in
	// the current map reads a baseGen and a base at least as new as the ones
	// that map was swapped in with, and a read that joins its flight took the
	// same slot, before any later swap. baseGen BEFORE the base pointer:
	// Replace publishes the new base and only THEN bumps baseGen, so a build
	// that observed the new base can never carry a stamp that still looks
	// current. The worst case is a build that read gen=N and base=N+1's value
	// — it stamps N and is rebuilt, never served stale. The slot's inval
	// before the overlay reads the rows: InvalidateTenant runs after the write
	// committed, so a build that read the count it left reads the written
	// rows, and one that read an older count is stamped older.
	m := s.tenants.Load()
	sl := s.slot(m, tenantScope)
	g := s.baseGen.Load()
	b := s.p.Load()
	k := sl.inval.Load()
	// The build does not end with the caller that started it: every caller
	// that asks meanwhile gets its result, and a failed build answers all of
	// them with the base. A caller whose ctx ends first answers with the base
	// alone.
	cfg, err := s.flight.Do(ctx, flightKey(sl, g, k), func(ctx context.Context) (*Config, error) {
		// A build that leaves no generation in its slot (it failed, was
		// declined, panicked, or was overtaken) does not keep the slot: with
		// no generation in it, the slot goes out of the map (tenantSlot), and
		// the next read adds a fresh one. An overtaken build's slot is out of
		// the map already or in a map a Replace swapped out; then this does
		// nothing. A read that took the slot just before shares its flight or
		// builds into it, and the read after that builds once more. The build
		// does it and not its callers: one that leaves early would take the
		// slot of a build that still runs. A build whose callers have all
		// left can still do that to the one after it, when it is slow to
		// return; the read after that builds once more.
		defer func() {
			if sl.entry.Load() == nil {
				m.CompareAndDelete(tenantScope, sl)
			}
		}()
		if e := sl.entry.Load(); e != nil && e.gen == g && e.inval == k {
			return e.cfg, nil // another flight built it while we queued
		}
		cfg, err := s.overlay(ctx, b, tenantScope)
		if err == nil {
			// The last caller left while the overlay read: a read it takes
			// as optional may have failed with ctx, and the generation is
			// missing a part nobody would rebuild.
			err = ctx.Err()
		}
		if err != nil {
			return nil, err
		}
		if cfg == nil {
			return nil, nil // overlay declined a generation; caller falls back to base
		}
		// Published only while no Replace or invalidation has overtaken the
		// build. One that lands between this check and the store has taken
		// the slot out of the map (InvalidateTenant) or swapped the map
		// (Replace) before the store: the entry lands where no later read
		// looks, so it cannot displace a newer build's generation (issue
		// #754), and it keeps the stamps the build started from, which a read
		// that found the slot before rejects (cached). The generation answers
		// the callers of this flight either way: each of them took this slot
		// and read these stamps, so each started before what overtook it.
		if s.baseGen.Load() == g && sl.inval.Load() == k {
			if publishHook != nil {
				publishHook(tenantScope)
			}
			sl.entry.Store(&tenantEntry{cfg: cfg, gen: g, inval: k})
		}
		return cfg, nil
	})
	// Fail-safe, self-healing: an overlay error or decline yields the base
	// generation and is NOT cached, so the next access retries.
	if err != nil || cfg == nil {
		return base, false
	}
	return cfg, true
}

// InvalidateTenant drops exactly one tenant generation; the next
// SnapshotForRequest/SnapshotForTenant for that scope rebuilds it lazily.
// Called by the NOTIFY listener dispatch on a tenant-scope settings write,
// after the write committed. It takes the scope's slot out of the map, then
// counts the invalidation in it: a build that read the rows before the write
// stores into a slot no later read finds, and a read that found the slot
// before sees the count moved past the build's stamp (tenantEntry). The
// slot goes rather than stays empty, so the map does not grow with every
// scope invalidated between two Replaces (issue #754). A scope without a slot
// has no generation and no build that has read its stamps; the next build
// reads the rows after this call.
func (s *Store) InvalidateTenant(tenantScope string) {
	if v, ok := s.tenants.Load().LoadAndDelete(tenantScope); ok {
		sl := v.(*tenantSlot)
		sl.inval.Add(1)
		sl.entry.Store(nil)
	}
}

// Replace validates and atomically publishes a new base generation. Any
// SeverityError rejects the swap and returns the findings as the error;
// warnings pass. On success it bumps baseGen and wipes the tenant cache: every
// tenant generation is derived from the base, so a new base makes all
// derivations stale. The wipe is O(1) (pointer swap to a fresh map); rebuilds
// happen lazily on the next per-tenant access. Consumer coverage is complete
// since F1-W7 (every handler, the scheduler and the dream pipeline read
// snapshots per operation), but no CLI/API path calls Replace before the F2
// settings API ships — until then it is reachable from tests only.
func (s *Store) Replace(c *Config) error {
	issues := Validate(c)
	if HasErrors(issues) {
		var b strings.Builder
		for _, is := range issues {
			if is.Severity != SeverityError {
				continue
			}
			if b.Len() > 0 {
				b.WriteString("; ")
			}
			fmt.Fprintf(&b, "%s: %s", is.Field, is.Msg)
		}
		return fmt.Errorf("config rejected: %s", b.String())
	}
	s.p.Store(c)                 // 1. publish new base
	s.baseGen.Add(1)             // 2. bump gen AFTER the base swap (read-order invariant above)
	s.tenants.Store(&sync.Map{}) // 3. wipe tenant cache (lazy rebuild)
	return nil
}
