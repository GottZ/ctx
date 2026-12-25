package backends

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GottZ/ctx/internal/failover"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/prompts"
	"github.com/jackc/pgx/v5"
)

// SecretResolver resolves an F2 secret name to its plaintext FOR one pool row
// scope and host: a _global row resolves the _global secret, a tenant row
// resolves its own tenant's secret (with the operator-granted _global fallback
// only behind the tenant's allow_shared_secrets opt-in AND only for the origin
// of a _global row carrying the same ref — settings.BackendSecretResolver,
// store.BackendSecretScopes). Scope and host are the ROW's, never the caller's,
// so a tenant-admin row can never name an operator secret it was not granted
// (GHSA 2026-10-31 §1) nor carry a granted one to a host of its own choosing
// (§B). Errors must be value-free (store.ResolveSecret contract). The pool
// never persists the resolved value — it lives in the in-memory snapshot only.
// An error that answers the question — there is no key under the ref — wraps
// ErrNoKey; any other means the lookup got no answer (the database refused it
// in passing).
type SecretResolver func(ctx context.Context, name, scope, host string) (string, error)

// ErrNoKey marks a SecretResolver error that is an answer: the row's ref has
// no usable key until somebody writes one or starts the server with another
// master key (Backend.KeyAbsent).
var ErrNoKey = errors.New("no key under the ref")

// ExclusionReason names why one backend did not make a chain. Reasons go to
// slog and the admin-gated status surface ONLY — client errors stay generic
// (topology/presence disclosure, design 03 §2.4.3).
type ExclusionReason struct {
	Backend string `json:"backend"`
	Reason  string `json:"reason"`
}

// ErrNoEligibleBackend is returned when a chain comes up empty. Trust beats
// availability ALWAYS — there is no silent escalation across trust borders.
type ErrNoEligibleBackend struct {
	Role     string
	Required Sensitivity
	Excluded []ExclusionReason
}

func (e *ErrNoEligibleBackend) Error() string {
	return fmt.Sprintf("backends: no eligible backend for role %q (required sensitivity %q)", e.Role, e.Required)
}

type healthState struct {
	cooldownUntil    time.Time
	consecutiveFails int
	lastErrClass     ErrClass
	lastErrAt        time.Time
	lastOK           time.Time
	// peerInstance is the last Ctx-Instance the row answered with ("" =
	// never; NotePeerInstance, F-W4) — the source of HintAnswersAsCtxInstance.
	peerInstance string
	// busyUntil is the busy hint (RouteMark.Busy): the row's peer answered
	// busy, and until then its group's choice passes it over while an equal
	// row is free. No failure: it touches neither the streak nor the
	// cooldown nor the last error class (ReportFailure).
	busyUntil time.Time
	// sitOutUntil ends the sit-out (RouteMark.SitsOut): set by a failure
	// about the row's health (sitsOutAfter) to its window (sitOutFor of the
	// streak), cleared by a success. Its own state, not read off the last
	// error class: a later request-specific failure (a bad request of an
	// attempt already running on the row) neither ends nor stretches it.
	sitOutUntil time.Time
	// The books of the reloads started for the row's missing key
	// (ReloadForKey): keyReloads counts them since the start of the process,
	// keyTries those that ended without the key since the row last had it,
	// and keyRetryAt is when the next may start.
	keyReloads int
	keyTries   int
	keyRetryAt time.Time
	// keyCooled marks a cooldown that a ClassKeyUnresolved failure set: the
	// reload that brings the key ends it (publish).
	keyCooled bool
}

// Profile is one row of context_disable_profiles (092, Web-UX U01-W1): a named,
// scope-filtered set of backends that a disable-toggle takes out of every chain.
// W1 only LOADS profiles into the snapshot — the chain-time exclusion arm is
// W2. The slice in the snapshot is ORDER BY name (load-fixed, never Go-map
// order) so the status-payload diffKey stays byte-stable tick over tick.
type Profile struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Label       string `json:"label"`
	Description string `json:"description"`
	Active      bool   `json:"active"`
	Reserved    bool   `json:"reserved"`
	Scope       string `json:"scope"`
}

type snapshot struct {
	backends []Backend
	// profiles is ORDER BY name (loadProfilesSQL) — deterministic, so any
	// consumer that marshals it (status frame) produces a stable diffKey.
	profiles []Profile
	// disabledBy maps backend_id → the comma-joined, SORTED names of the ACTIVE
	// profiles that contain it (precomputed at reload). W2's chain arm pays a
	// single map lookup; W1 only builds it. Empty string / absent = no active
	// profile disables the backend.
	disabledBy map[string]string
	// memberOf maps backend_id → the SORTED names of ALL profiles it is a member
	// of, REGARDLESS of active (092, U01-W4). This is the membership truth the
	// backend-config surface renders (disable_profiles field + the W6 checkbox
	// dialog needs inactive membership too); disabledBy only carries the ACTIVE
	// subset. Precomputed in the same atomic swap so the backend-list view is
	// consistent with the chain's snapshot without a second query. Absent = the
	// backend belongs to no profile.
	memberOf map[string][]string
	// memberCount maps profile ID → its total membership count (active or not),
	// precomputed per reload (092, U01-W7). Keyed by ID — NOT name — so two
	// same-named profiles in different scopes (possible under AM-5 tenant
	// scoping, UNIQUE(scope,name)) never cross-count each other's members. The
	// status frame's member_count reads this exact figure.
	memberCount map[string]int
	// embedProfiles is the embedding model register (context_embed_models,
	// migration 200), loaded in the same reload as the backends; every row
	// in backends carries the same map (Backend.EmbedProfiles).
	embedProfiles EmbedProfiles
	version       int64
	loadedAt      time.Time
}

// Pool is the declarative backend pool: an immutable snapshot of
// context_backends (atomic pointer swap, F1 store pattern) plus in-memory
// per-backend health that survives reloads and dies with the process.
type Pool struct {
	q       pgxdb.Querier
	secrets SecretResolver
	snap    atomic.Pointer[snapshot]
	version atomic.Int64
	// reloadSlot serializes Reload (one slot): a reload that started reading
	// earlier stores its snapshot before a later one starts reading, so the
	// later read is always the one that stays. Unserialized, a reload that
	// read before a cutover's commit (a ReloadForKey, a handler
	// mutation) could store after the cutover's synchronous reload and bring
	// the pre-flip model_map back until the next reload. A slot rather than a
	// mutex: a reload waits for it only as long as its own context (PR #638
	// review — a reload stalled in its read held a mutex, and an admin
	// write's follow-up reload with its 10-s bound waited at Lock past it).
	reloadSlot chan struct{}

	healthM sync.Mutex
	health  map[string]*healthState // key = Backend.ID
	// keyReloading is true while a reload started for a missing key runs
	// (ReloadForKey: one at a time).
	keyReloading bool

	// loops are the rows that proved to lead back to this instance
	// (MarkSelfLoop): out of every chain while a mark holds. Lock-free reads.
	// loopM makes a mark's look at the row and its write one step against
	// the drop of the marks a reload's change of a row ends (retainLoops).
	loops failover.Loops
	loopM sync.Mutex

	// Capability probe state (FOLGE-Z Z1, capability.go): the last result
	// per row (key = Backend.ID; survives a reload of an unchanged row like
	// health does), the change hooks, the reload kick of RunCapabilityProbe
	// and the per-row probe bound (CapabilityProbeTimeout; tests shorten it).
	capM       sync.Mutex
	caps       map[string]capEntry
	capHooks   []func()
	capKick    chan struct{}
	capTimeout time.Duration
}

// NewPool creates an empty pool bound to its row source and secret resolver.
// Call Reload to publish the first snapshot. secrets may be nil (keyless
// stub, P1–P4): api_key_refs then resolve to empty keys with a warning.
func NewPool(q pgxdb.Querier, secrets SecretResolver) *Pool {
	p := &Pool{q: q, secrets: secrets, health: make(map[string]*healthState),
		caps: make(map[string]capEntry), capKick: make(chan struct{}, 1), capTimeout: CapabilityProbeTimeout,
		reloadSlot: make(chan struct{}, 1)}
	p.snap.Store(&snapshot{})
	return p
}

const loadBackendsSQL = `
SELECT id, name, base_url, protocol, provider_class, api_key_ref, trust,
       locality, roles, model_map, timeouts, num_ctx, priority, enabled,
       extra_headers, extra_body, limits, metadata, scope
  FROM context_backends
 ORDER BY scope, name`

// loadProfilesSQL loads the disable-profile registry (092). ORDER BY name is
// load-fixed on purpose (analog loadBackendsSQL ORDER BY scope,name): the
// profiles slice feeds the status payload, whose diffKey marshals the whole
// event every tick — an unstable order would re-broadcast without a state
// change (§4.1/§4.5.5 fan-out storm).
const loadProfilesSQL = `
SELECT id, name, label, description, active, reserved, scope
  FROM context_disable_profiles
 ORDER BY name`

// loadProfileMembershipsSQL loads the profile↔backend join (092). ORDER BY
// profile_id, backend_id is load-fixed; disabledBy sorts the joined names by
// name independently, so the map value is stable regardless of row order.
const loadProfileMembershipsSQL = `
SELECT profile_id, backend_id
  FROM context_disable_profile_backends
 ORDER BY profile_id, backend_id`

// reloadAfterRowsHook runs inside Reload between the read of the rows and
// the reads after it — a test seam for a write in that window (PR #638
// review); nil in production.
var reloadAfterRowsHook func()

// Reload loads context_backends, resolves api_key_refs in-memory and swaps
// the snapshot atomically. Triggers: boot, NOTIFY (entity=context_backends),
// synchronous after every backend-* mutation, and a row refused for want of
// its key (ReloadForKey). A failed reload keeps the previous snapshot active
// (settings.Reload doctrine); a failed secret resolution keeps the BACKEND
// (keyless, KeyUnresolved): its next refusal at call time starts a reload.
func (p *Pool) Reload(ctx context.Context) error { return p.reload(ctx, false) }

// reload is Reload. forKey marks the one a row's missing key started
// (runKeyReload): it books the rows it leaves without theirs (publish), and
// for the other rows a lookup without an answer changes nothing — a row keeps
// the key, or the answer that there is none, it had for the same ref, scope
// and host. One tenant's refusal would otherwise take the key of another's
// row when that row's lookup fails in passing at this moment. A reload after
// a write leaves such a row without its key, as before: the write may be the
// one that revoked it, and the row's next refusal looks again.
func (p *Pool) reload(ctx context.Context, forKey bool) (err error) {
	select {
	case p.reloadSlot <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("backends: reload: waiting for the reload before it: %w", ctx.Err())
	}
	defer func() {
		if err != nil && forKey {
			// Nothing published. Booked while the slot is held: the rows are
			// the ones this reload read beside, no other's.
			p.healthM.Lock()
			p.bookMissingKeys(p.snap.Load().backends)
			p.healthM.Unlock()
		}
		<-p.reloadSlot
	}()
	var before map[string]*Backend
	if forKey {
		cur := p.snap.Load().backends
		before = make(map[string]*Backend, len(cur))
		for i := range cur {
			before[cur[i].ID] = &cur[i]
		}
	}

	// The rows, the disable profiles and the embedding model register come
	// from one database snapshot (PR #638 review): read one after the other,
	// a write between them — a cutover's flip and a prefix change of the
	// model it leaves — gave a model/prefix pair that never existed together.
	// A source that opens transactions (the pool, a pgx.Conn) is read in one
	// repeatable-read, read-only transaction; a plain Querier (test doubles)
	// is read as before. Secrets are resolved after the read, outside it.
	var (
		loaded        []Backend
		profiles      []Profile
		memberships   []profileMembership
		embedProfiles EmbedProfiles
	)
	read := func(q pgxdb.Querier) error {
		var err error
		if loaded, err = loadBackends(ctx, q); err != nil {
			return err
		}
		if reloadAfterRowsHook != nil {
			reloadAfterRowsHook()
		}
		// Disable profiles + memberships (092, U01-W1) go into the SAME
		// atomic swap as the backends — chain-time consumers (W2) always see
		// backends and profile state consistent to each other. A failed load
		// keeps the previous snapshot (settings.Reload doctrine), same as a
		// failed backend load.
		if profiles, memberships, err = loadProfiles(ctx, q); err != nil {
			return err
		}
		// The embedding model register (migration 200) goes into the same
		// swap and onto every row: the model a role resolves to (model_map)
		// and the prefixes that model embeds under are always of one read — a
		// cutover's model_map flip brings its prefixes along in the same
		// reload.
		embedProfiles, err = loadEmbedProfiles(ctx, q)
		return err
	}
	if b, ok := p.q.(pgxdb.Beginner); ok {
		err = pgxdb.WriteOpts(ctx, b, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
			pgxdb.Stages{Begin: "backends: load: begin", Commit: "backends: load: commit"},
			func(tx pgx.Tx) error { return read(tx) })
	} else {
		err = read(p.q)
	}
	if err != nil {
		return err
	}
	for i := range loaded {
		b := &loaded[i]
		warnUnresolvedPrompts(slog.Default(), b)
		if b.APIKeyRef != "" {
			if p.secrets == nil {
				b.KeyAbsent = true
				slog.Warn("backends: no secret resolver configured — backend stays keyless",
					"backend", b.Name, "api_key_ref", b.APIKeyRef)
			} else if key, err := p.secrets(ctx, b.APIKeyRef, b.Scope, b.Host); err != nil {
				if cerr := ctx.Err(); cerr != nil {
					// The reload's own context ended during the lookup (a
					// caller's deadline, a shutdown): no snapshot is
					// published — the previous one stays, with its keys, and
					// the caller sees the error and can try again (review bot
					// on #657: the drain of ReloadAfterSpaceMoved runs each
					// attempt under a deadline, and a keyless snapshot with a
					// nil error ended it as a success).
					return fmt.Errorf("backends: reload: secret of %s: %w", b.Name, cerr)
				}
				// Error is value-free by the resolver contract. Keep the
				// backend: a refusal at call time starts a reload (ReloadForKey).
				b.KeyAbsent = errors.Is(err, ErrNoKey)
				if prev := before[b.ID]; prev != nil && !b.KeyAbsent && prev.APIKeyRef == b.APIKeyRef && prev.Scope == b.Scope && prev.Host == b.Host {
					b.APIKey, b.KeyAbsent = prev.APIKey, prev.KeyAbsent
				}
				if b.APIKey != "" {
					slog.Warn("backends: secret lookup got no answer — backend keeps the key it had",
						"backend", b.Name, "api_key_ref", b.APIKeyRef, "error", err)
				} else {
					slog.Error("backends: secret resolution failed — backend stays keyless",
						"backend", b.Name, "api_key_ref", b.APIKeyRef, "error", err)
				}
			} else {
				b.APIKey = key
			}
		}
		b.EmbedProfiles = embedProfiles
	}

	v := p.version.Add(1)
	snap := &snapshot{
		backends:      loaded,
		profiles:      profiles,
		disabledBy:    buildDisabledBy(profiles, memberships),
		memberOf:      buildMemberOf(profiles, memberships),
		memberCount:   buildMemberCounts(memberships),
		embedProfiles: embedProfiles,
		version:       v,
		loadedAt:      time.Now(),
	}
	p.publish(snap, forKey)
	slog.Info("backends: snapshot reloaded", "version", v,
		"backends", len(loaded), "profiles", len(profiles), "embed_models", len(embedProfiles))
	p.retainLoops(loaded)
	p.afterReload(loaded)
	return nil
}

// loadBackends reads the rows of context_backends (one Reload's first read).
func loadBackends(ctx context.Context, q pgxdb.Querier) ([]Backend, error) {
	rows, err := q.Query(ctx, loadBackendsSQL)
	if err != nil {
		return nil, fmt.Errorf("backends: load: %w", err)
	}
	defer rows.Close()
	var loaded []Backend
	for rows.Next() {
		b, err := scanBackend(rows)
		if err != nil {
			return nil, fmt.Errorf("backends: scan: %w", err)
		}
		loaded = append(loaded, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("backends: load: %w", err)
	}
	return loaded, nil
}

// loadEmbedProfilesSQL reads the embedding model register (114, prefixes since
// 200). Every row is loaded, also one whose prefixes are both NULL: a row is
// what makes a model "registered" (the migration arm's guard asks that), and
// the register holds one row per model, not one per block.
const loadEmbedProfilesSQL = `
SELECT model_key, query_prefix, document_prefix, native_dims, stored_dims, matryoshka
  FROM context_embed_models
 ORDER BY model_key`

// loadEmbedProfiles reads the register for one reload. An error bubbles up so
// Reload keeps the previous snapshot: a snapshot without the register would
// embed every model with the built-in prefixes — a registered model with other
// prefixes would then embed into another space under its own name.
func loadEmbedProfiles(ctx context.Context, q pgxdb.Querier) (EmbedProfiles, error) {
	rows, err := q.Query(ctx, loadEmbedProfilesSQL)
	if err != nil {
		return nil, fmt.Errorf("backends: load embed models: %w", err)
	}
	defer rows.Close()
	out := EmbedProfiles{}
	for rows.Next() {
		var key string
		var prof EmbedProfile
		if err := rows.Scan(&key, &prof.QueryPrefix, &prof.DocumentPrefix, &prof.NativeDims, &prof.StoredDims, &prof.Matryoshka); err != nil {
			return nil, fmt.Errorf("backends: scan embed model: %w", err)
		}
		out[key] = prof
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("backends: load embed models: %w", err)
	}
	return out, nil
}

// EmbedProfiles returns the embedding model register of the current snapshot
// (context_embed_models, migration 200): for a Backend built outside a reload
// (the equivalence probe's unsaved candidate) that must embed exactly as a
// pool row would, and for the register's operator view. Snapshot-owned —
// read-only. A nil pool has no register (every model embeds with the
// built-in prefixes).
func (p *Pool) EmbedProfiles() EmbedProfiles {
	if p == nil {
		return nil
	}
	return p.snap.Load().embedProfiles
}

// profileMembership is one context_disable_profile_backends row (092).
type profileMembership struct {
	profileID string
	backendID string
}

// loadProfiles reads the disable-profile registry and its memberships (092).
// Both queries carry a load-fixed ORDER BY (see the SQL consts). Errors bubble
// up so Reload keeps the previous snapshot rather than publishing a partial one.
func loadProfiles(ctx context.Context, q pgxdb.Querier) ([]Profile, []profileMembership, error) {
	prows, err := q.Query(ctx, loadProfilesSQL)
	if err != nil {
		return nil, nil, fmt.Errorf("backends: load profiles: %w", err)
	}
	defer prows.Close()
	var profiles []Profile
	for prows.Next() {
		var pr Profile
		if err := prows.Scan(&pr.ID, &pr.Name, &pr.Label, &pr.Description,
			&pr.Active, &pr.Reserved, &pr.Scope); err != nil {
			return nil, nil, fmt.Errorf("backends: scan profile: %w", err)
		}
		profiles = append(profiles, pr)
	}
	if err := prows.Err(); err != nil {
		return nil, nil, fmt.Errorf("backends: load profiles: %w", err)
	}

	mrows, err := q.Query(ctx, loadProfileMembershipsSQL)
	if err != nil {
		return nil, nil, fmt.Errorf("backends: load memberships: %w", err)
	}
	defer mrows.Close()
	var memberships []profileMembership
	for mrows.Next() {
		var m profileMembership
		if err := mrows.Scan(&m.profileID, &m.backendID); err != nil {
			return nil, nil, fmt.Errorf("backends: scan membership: %w", err)
		}
		memberships = append(memberships, m)
	}
	if err := mrows.Err(); err != nil {
		return nil, nil, fmt.Errorf("backends: load memberships: %w", err)
	}
	return profiles, memberships, nil
}

// buildDisabledBy precomputes backend_id → comma-joined SORTED names of the
// ACTIVE profiles containing it. Names are sorted explicitly (not left to the
// membership row order) so the value is byte-stable — the constructive proof
// against a diffKey-instability fan-out storm (§4.1). Backends not disabled by
// any active profile are absent from the map (Go zero value "" on lookup).
func buildDisabledBy(profiles []Profile, memberships []profileMembership) map[string]string {
	activeName := make(map[string]string, len(profiles))
	for _, pr := range profiles {
		if pr.Active {
			activeName[pr.ID] = pr.Name
		}
	}
	names := make(map[string][]string)
	for _, m := range memberships {
		if n, ok := activeName[m.profileID]; ok {
			names[m.backendID] = append(names[m.backendID], n)
		}
	}
	out := make(map[string]string, len(names))
	for bid, ns := range names {
		sort.Strings(ns)
		out[bid] = strings.Join(ns, ",")
	}
	return out
}

// buildMemberOf precomputes backend_id → SORTED names of ALL profiles containing
// it, regardless of active (092, U01-W4). Unlike buildDisabledBy (active only,
// chain-facing) this is the full membership truth the backend-config surface
// renders. Names are sorted explicitly so the value is byte-stable (no Go-map
// iteration order leaks outward). A backend in no profile is absent from the map.
func buildMemberOf(profiles []Profile, memberships []profileMembership) map[string][]string {
	name := make(map[string]string, len(profiles))
	for _, pr := range profiles {
		name[pr.ID] = pr.Name
	}
	out := make(map[string][]string)
	for _, m := range memberships {
		if n, ok := name[m.profileID]; ok {
			out[m.backendID] = append(out[m.backendID], n)
		}
	}
	for bid := range out {
		sort.Strings(out[bid])
	}
	return out
}

// buildMemberCounts precomputes profile ID → total membership count, active or
// not (092, U01-W7). ID-keyed on purpose: name-keyed aggregation would let two
// same-named profiles in different scopes (legal under AM-5, UNIQUE(scope,name))
// cross-count each other's members and report a wrong figure in the status
// frame. A membership row whose profile vanished mid-load cannot exist (FK), so
// no existence filter is needed.
func buildMemberCounts(memberships []profileMembership) map[string]int {
	out := make(map[string]int)
	for _, m := range memberships {
		out[m.profileID]++
	}
	return out
}

// Profiles returns the current disable-profile registry snapshot (092), ORDER
// BY name. Readers dereference once per operation, like Snapshot.
func (p *Pool) Profiles() []Profile {
	return p.snap.Load().profiles
}

// MemberCounts returns the precomputed profile-ID → membership-count map from
// the current snapshot (092, U01-W7). The status frame's member_count reads it
// (buildStatusProfiles); ID-keyed, see buildMemberCounts. Snapshot-owned —
// read-only.
func (p *Pool) MemberCounts() map[string]int {
	return p.snap.Load().memberCount
}

// MemberOf returns the precomputed backend_id → ALL-profile-names map from the
// current snapshot (092, U01-W4). The backend-list/create/update view reads it
// to render disable_profiles (full membership, incl. profiles that are inactive
// right now). The returned map + its slices are snapshot-owned — read-only.
func (p *Pool) MemberOf() map[string][]string {
	return p.snap.Load().memberOf
}

// DisabledBy returns the precomputed backend_id → active-profile-names map from
// the current snapshot (092). W2's chain arm reads it; W1 exposes it for the
// snapshot probe. The returned map is snapshot-owned — treat it as read-only.
func (p *Pool) DisabledBy() map[string]string {
	return p.snap.Load().disabledBy
}

// scanBackend maps one context_backends row onto the Backend type,
// normalizing model_map short forms ("model-id" → ModelSpec{Model:…}).
func scanBackend(rows pgx.Rows) (Backend, error) {
	var (
		b                       Backend
		apiKeyRef               *string
		numCtx                  *int
		modelMap, timeouts      []byte
		extraHeaders, extraBody []byte
		limits, metadata        []byte
		trust, locality         string
		protocol                string
	)
	if err := rows.Scan(&b.ID, &b.Name, &b.Host, &protocol, &b.ProviderClass,
		&apiKeyRef, &trust, &locality, &b.Roles, &modelMap, &timeouts, &numCtx,
		&b.Priority, &b.Enabled, &extraHeaders, &extraBody, &limits, &metadata,
		&b.Scope); err != nil {
		return b, err
	}
	b.Protocol = Protocol(protocol)
	b.Trust = Trust(trust)
	b.Locality = locality
	if apiKeyRef != nil {
		b.APIKeyRef = *apiKeyRef
	}
	if numCtx != nil {
		b.NumCtx = *numCtx
	}
	var err error
	if b.ModelMap, err = ReadModelMap(b.Name, modelMap); err != nil {
		return b, fmt.Errorf("backend %s: model_map: %w", b.Name, err)
	}
	if err = unmarshalInto(timeouts, &b.Timeouts); err != nil {
		return b, fmt.Errorf("backend %s: timeouts: %w", b.Name, err)
	}
	if err = unmarshalInto(extraHeaders, &b.ExtraHeaders); err != nil {
		return b, fmt.Errorf("backend %s: extra_headers: %w", b.Name, err)
	}
	if err = unmarshalInto(extraBody, &b.ExtraBody); err != nil {
		return b, fmt.Errorf("backend %s: extra_body: %w", b.Name, err)
	}
	if err = unmarshalInto(limits, &b.Limits); err != nil {
		return b, fmt.Errorf("backend %s: limits: %w", b.Name, err)
	}
	if err = unmarshalInto(metadata, &b.Metadata); err != nil {
		return b, fmt.Errorf("backend %s: metadata: %w", b.Name, err)
	}
	return b, nil
}

func unmarshalInto[T any](raw []byte, dst *T) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

// ParseModelMap normalizes the model_map JSONB: values are either the string
// short form "model-id" or the ModelSpec object form. Exported because the
// API validation parses candidate payloads through the same code path — and
// that parse is strict: an entry field of the wrong JSON type is an error.
func ParseModelMap(raw []byte) (map[string]ModelSpec, error) {
	return parseModelMap(raw, nil)
}

// specStrict is the part of a model_map entry a stored row's read
// (ReadModelMap) keeps strict: model and params, as they always were. The
// fields added after them — thinking, prompts, gates — are dropped when their
// JSON has the wrong type, instead of failing the row: a release without them
// ignored them, so a value written with psql past the validation took nothing
// down then and must not now. A dropped prompts sends the row's calls the
// body, the wording every row can answer; dropped gates leave its answers at
// the settings' gates. A new optional entry field is read
// in readSpecTolerant the way these are.
type specStrict struct {
	Model  string         `json:"model"`
	Params map[string]any `json:"params,omitempty"`
}

// ReadModelMap is ParseModelMap for a stored row (the pool's scan, the embed
// migration's and cutover's reads of context_backends): an optional field
// value of the wrong JSON type is dropped from its entry, with a warning that
// names the row, the role and the field, instead of failing the row — and,
// in the pool, the Reload of every row (the first scan error ends it: a boot
// would start with an empty pool). Everything else fails as in ParseModelMap.
func ReadModelMap(row string, raw []byte) (map[string]ModelSpec, error) {
	return parseModelMap(raw, func(role, field string, err error) {
		slog.Warn("backends: model_map entry field of the wrong type dropped on read — fix the row through backend-update",
			"backend", row, "role", role, "field", field, "error", err)
	})
}

// parseModelMap is the parse of both; dropped nil is the strict one.
func parseModelMap(raw []byte, dropped func(role, field string, err error)) (map[string]ModelSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var rough map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rough); err != nil {
		return nil, err
	}
	out := make(map[string]ModelSpec, len(rough))
	for role, v := range rough {
		var short string
		if err := json.Unmarshal(v, &short); err == nil {
			out[role] = ModelSpec{Model: short}
			continue
		}
		var spec ModelSpec
		err := json.Unmarshal(v, &spec)
		if err != nil && dropped != nil {
			spec, err = readSpecTolerant(v, func(field string, err error) { dropped(role, field, err) })
		}
		var gate *WriteGateError
		if errors.As(err, &gate) {
			return nil, fmt.Errorf("role %q: %w", role, gate)
		}
		if err != nil {
			return nil, fmt.Errorf("role %q: neither string nor {model,params} object", role)
		}
		out[role] = spec
	}
	return out, nil
}

// readSpecTolerant reads the entry v into a ModelSpec with a thinking, a
// prompts or a gates of the wrong JSON type (or no write gate) dropped (reported to dropped) instead of
// failing it. model and params are decoded from v's own bytes into
// specStrict — the same key matching as the full decode, a repeated key in
// another letter case read as on a release without the optional fields — and
// each optional field on its own; a model or params of the wrong type fails
// the entry.
func readSpecTolerant(v json.RawMessage, dropped func(field string, err error)) (ModelSpec, error) {
	var strict specStrict
	if err := json.Unmarshal(v, &strict); err != nil {
		return ModelSpec{}, err
	}
	spec := ModelSpec{Model: strict.Model, Params: strict.Params}
	var thinking struct {
		Thinking *ThinkingSpec `json:"thinking"`
	}
	if err := json.Unmarshal(v, &thinking); err != nil {
		dropped("thinking", err)
	} else {
		spec.Thinking = thinking.Thinking
	}
	var picks struct {
		Prompts map[string]string `json:"prompts"`
	}
	if err := json.Unmarshal(v, &picks); err != nil {
		dropped("prompts", err)
	} else {
		spec.Prompts = picks.Prompts
	}
	var gates struct {
		Gates WriteGateOverrides `json:"gates"`
	}
	if err := json.Unmarshal(v, &gates); err != nil {
		dropped("gates", err)
	} else {
		spec.Gates = gates.Gates
	}
	return spec, nil
}

// Snapshot returns the current immutable backend list. Readers dereference
// ONCE per operation — never mix backends from two generations.
func (p *Pool) Snapshot() []Backend {
	return p.snap.Load().backends
}

// SeedSnapshotForTest publishes a static snapshot without a database. Test
// seam only (handler confirm/validation paths) — production snapshots come
// exclusively from Reload.
func (p *Pool) SeedSnapshotForTest(bs []Backend) {
	p.snap.Store(&snapshot{backends: bs, version: -1, loadedAt: time.Now()})
}

// SeedSnapshotDisabledByForTest is SeedSnapshotForTest plus a precomputed
// disabledBy map (backend_id → comma-joined SORTED active-profile names, the
// shape buildDisabledBy produces at Reload). Test seam only, and a separate
// one because profile membership never touches the Enabled column: the
// "enabled but profile-disabled" state — the one the chain and PrimaryModel
// exclude — is unreachable through the fixture above.
func (p *Pool) SeedSnapshotDisabledByForTest(bs []Backend, disabledBy map[string]string) {
	p.snap.Store(&snapshot{backends: bs, disabledBy: disabledBy, version: -1, loadedAt: time.Now()})
}

// VisibleTo reports whether a backend in scope bScope may be reached by caller
// tenant (04-W2/T34, egress isolation). Exported so the admin surface (T37,
// backend-list filter + backend-update/delete pre-check) rests on the exact
// same predicate as Chain's egress gate — one definition of "visible". A
// '_global' backend — or an unscoped
// row (Scope == "", pre-062 / test-seeded; the DB enforces NOT NULL DEFAULT
// '_global', so "" is test-only) — is shared and visible to everyone. A
// tenant-private backend is visible only to its own tenant. An empty or
// '_'-reserved caller tenant (the __UNAUTHORIZED__ sentinel, 003:48/052:83, or
// any reserved value) sees ONLY shared backends — never a same-named
// tenant-private one (fail-closed, design/04 §5.7). The '_'-prefix guard is
// defense-in-depth: handlers already reject !ar.IsValid before Chain
// (middleware.go:179), but a security axis names its sentinel explicitly rather
// than trust two non-local layers.
func VisibleTo(bScope, tenant string) bool {
	if bScope == "" || bScope == GlobalScope {
		return true
	}
	if tenant == "" || strings.HasPrefix(tenant, "_") {
		return false
	}
	return bScope == tenant
}

// Chain returns the eligible backends for one operation, in attempt order:
// filter (visibleTo(tenant) && enabled && role && !profile-disabled &&
// trust.Allows(required)), sort (inCooldown ASC, priority DESC, name ASC).
// Every row carries its RouteMark (pooled, cooled, sitting out): the walkers
// let the rows of one priority, model and scope share the load through the
// dispatcher (Balanced, balance.go) — the order is the fallback order.
// Cooldown never REMOVES — it sorts to the end, so a single-backend role stays
// reachable through its cooldown (order hint, not circuit breaker). tenant is
// the caller's scope (ar.HomeScope / sess.Scope); a foreign tenant-private
// backend is not in the chain BY CONSTRUCTION (no ExclusionReason — no topology
// disclosure, §4.1). Empty chain returns *ErrNoEligibleBackend with per-backend
// reasons for slog/admin status; the client-facing error stays generic at the
// handler.
func (p *Pool) Chain(role string, required Sensitivity, tenant string) ([]Backend, error) {
	return p.chainWhere(role, required, tenant, (*Backend).HasRole)
}

// chainWhere is Chain with the membership of the routing table as member:
// Chain's is "the row carries the role", PinChain's "the row sends exactly
// this model for the role". Every other gate — the tenant boundary first,
// enabled, an active disable-profile, trust — and the order are the one
// definition both share, so a gate added here holds for a pinned chain too.
func (p *Pool) chainWhere(role string, required Sensitivity, tenant string, member func(*Backend, string) bool) ([]Backend, error) {
	now := time.Now()
	eligible, excluded := p.eligible(p.snap.Load(), now, role, required, tenant, member)
	if len(eligible) == 0 {
		err := &ErrNoEligibleBackend{Role: role, Required: required, Excluded: excluded}
		slog.Warn("backends: empty chain", "role", role, "required", string(required),
			"excluded", fmt.Sprintf("%+v", excluded))
		return nil, err
	}

	marks := p.routeMarks(eligible, now)
	for i := range eligible {
		// The copy in the chain carries what the walk's balance reads
		// (Balanced): the cooldown that sorts it, the sit-out in its group
		// and the busy hint of its last busy answer.
		eligible[i].Route = marks[eligible[i].ID]
		eligible[i].Route.Pooled = true
		eligible[i].Route.pool = p
	}
	cooled := func(id string) bool { return marks[id].Cooled }
	sort.SliceStable(eligible, func(i, j int) bool {
		ci, cj := cooled(eligible[i].ID), cooled(eligible[j].ID)
		if ci != cj {
			return !ci // not-cooled first
		}
		if eligible[i].Priority != eligible[j].Priority {
			return eligible[i].Priority > eligible[j].Priority
		}
		return eligible[i].Name < eligible[j].Name
	})
	return eligible, nil
}

// eligible applies the gates of chainWhere to one snapshot: the rows that
// pass them, as copies in the snapshot's order and without a RouteMark, and
// the reasons of the rows of the routing table that do not.
func (p *Pool) eligible(snap *snapshot, now time.Time, role string, required Sensitivity, tenant string,
	member func(*Backend, string) bool,
) (eligible []Backend, excluded []ExclusionReason) {
	for i := range snap.backends {
		b := &snap.backends[i]
		switch {
		case !VisibleTo(b.Scope, tenant):
			// Not visible to this tenant — no reason entry: a foreign
			// tenant-private backend is non-existent to this caller (egress
			// isolation, no topology disclosure §5.3). Checked FIRST so the
			// tenant boundary is the outermost gate.
		case !member(b, role):
			// Not part of this role's routing table — no reason entry, the
			// row was never a candidate. So disabled backends of unrelated
			// roles don't spam the exclusion reasons.
		case !b.Enabled:
			excluded = append(excluded, ExclusionReason{b.Name, "disabled"})
		case snap.disabledBy[b.ID] != "":
			// An ACTIVE disable-profile (092, U01-W2) contains this backend. The
			// reason names the profile(s) (comma-joined, sorted at reload). Placed
			// AFTER !Enabled (that reason stays the more specific one) and BEFORE
			// trust. Since U01-W5 this is the ONLY exclusion mechanism — the legacy
			// gaming arm (parallel double-write) is gone; the eject profile is the
			// single source of truth.
			excluded = append(excluded, ExclusionReason{b.Name,
				"disabled by profile " + snap.disabledBy[b.ID]})
		case p.isSelfLooped(b, now):
			// The row proved to lead back to this instance (MarkSelfLoop):
			// every call on it would be a loop.
			excluded = append(excluded, ExclusionReason{b.Name, "self-loop: the row leads back to this instance"})
		case !b.Trust.Allows(required):
			excluded = append(excluded, ExclusionReason{b.Name,
				fmt.Sprintf("trust %s < required %s", b.Trust, required)})
		default:
			eligible = append(eligible, *b)
		}
	}
	return eligible, excluded
}

// ChainRows are the rows Chain(role, required, tenant) resolves to, for a
// caller that reads what a call would walk: the windows a prompt budget is
// derived from before the prompt is built (llm.PromptRows, #745), and /health
// for the windows of the synthesis chain (#708). In no order
// and with the cooldown alone in their RouteMark (Chain walks those rows
// last), so nothing to walk, and without the log line Chain writes for an
// empty chain: the call that follows resolves the chain itself and reports
// that.
func (p *Pool) ChainRows(role string, required Sensitivity, tenant string) []Backend {
	now := time.Now()
	rows, _ := p.eligible(p.snap.Load(), now, role, required, tenant, (*Backend).HasRole)
	marks := p.routeMarks(rows, now)
	for i := range rows {
		rows[i].Route.Cooled = marks[rows[i].ID].Cooled
	}
	return rows
}

// isSelfLooped is selfLooped (hop.go) as one bool, for the gates of Chain
// and TrustCeilings.
func (p *Pool) isSelfLooped(b *Backend, now time.Time) bool {
	_, out := p.selfLooped(b, now)
	return out
}

// RoleConfiguredFor reports whether any row VISIBLE to tenant carries the
// role, regardless of enabled/trust/cooldown. The rerank dispatch needs the
// distinction "role absent from the routing table" (⇒ LLM-judge substitute,
// a configuration alternative) vs "chain empty by trust/profile/disabled"
// (⇒ fail-open to RRF order, design 03 §2.5); the dream router picks the
// dream-embed role over embed on it (the bootstrap split); the topic labeller
// reports no-backend on it.
//
// tenant is the SAME value the caller then passes to Chain, so both answers
// come from one view of the routing table (VisibleTo). Counting every row
// instead — the earlier RoleConfigured — let one tenant's private row switch
// the decision for every other tenant: a tenant row carrying dream-embed made
// every other tenant's background-embed chain resolve dream-embed, which
// Chain then filtered to nothing (embed backfill parked, dream keyword embeds
// failed); a tenant row carrying rerank cut every other tenant's LLM-judge
// (§F-§8).
func (p *Pool) RoleConfiguredFor(role, tenant string) bool {
	snap := p.snap.Load()
	for i := range snap.backends {
		b := &snap.backends[i]
		if VisibleTo(b.Scope, tenant) && b.HasRole(role) {
			return true
		}
	}
	return false
}

// TrustCeilings is, for one role and one snapshot of the pool, the highest
// sensitivity rank each tenant's view of the pool can route: Shared for a
// view that sees the shared rows only, Private[scope] for a scope with a
// routable tenant-private row of its own (the shared rows count in). -1
// means nothing routes.
type TrustCeilings struct {
	Shared  int
	Private map[string]int
}

// For returns the ceiling of tenant's view.
func (c TrustCeilings) For(tenant string) int {
	if r, ok := c.Private[tenant]; ok {
		return r
	}
	return c.Shared
}

// TrustCeilings answers for every sensitivity and every tenant at once what
// Chain answers for one pair: Chain(role, s, tenant) is non-empty iff
// s.Rank() <= TrustCeilings(role).For(tenant). It applies Chain's gates
// (VisibleTo, role, enabled, active disable-profile) and takes the best
// trust where Chain compares it, from one snapshot and without a log line:
// Chain logs a WARN for every empty chain, which rules it out as a probe for
// a caller that needs the answer for many (scope, sensitivity) pairs before
// it picks anything (the query path's backfill, which leaves the pairs no
// backend takes out of its pick). A gate added to Chain belongs here too;
// TestTrustCeilingsMatchChain holds the two against each other.
func (p *Pool) TrustCeilings(role string) TrustCeilings {
	snap := p.snap.Load()
	now := time.Now()
	c := TrustCeilings{Shared: -1}
	for i := range snap.backends {
		b := &snap.backends[i]
		if !b.HasRole(role) || !b.Enabled || snap.disabledBy[b.ID] != "" || p.isSelfLooped(b, now) {
			continue
		}
		r := b.Trust.Rank()
		switch {
		case VisibleTo(b.Scope, ""): // shared row
			c.Shared = max(c.Shared, r)
		case VisibleTo(b.Scope, b.Scope): // tenant-private, reachable by its tenant
			if c.Private == nil {
				c.Private = map[string]int{}
			}
			if cur, ok := c.Private[b.Scope]; !ok || r > cur {
				c.Private[b.Scope] = r
			}
		}
	}
	for s, r := range c.Private {
		c.Private[s] = max(r, c.Shared)
	}
	return c
}

// PrimaryModel names the model of the highest-priority serving-eligible
// backend for a role — "the model that WOULD answer". Used for the response
// model field when the LLM step is skipped (score filter); empty when none
// qualifies.
//
// Serving-eligible means enabled AND not disabled by an ACTIVE profile — the
// same qualification the chain applies (Chain, the disabledBy arm above; since
// U01-W5 the ONLY exclusion mechanism, and profile membership lives in
// disabledBy, NOT in the enabled column). Without the profile check the
// "WOULD answer" claim broke as soon as a disable-profile was active: the
// answer would come from the failover backend while this returned the model of
// the disabled one. Trust and cooldown stay out on purpose — trust depends on
// the caller's sensitivity (not known here) and cooldown only reorders the
// chain, it never removes a backend.
//
// The answer describes the SERVER-GLOBAL serving truth: only shared backends
// (Scope == GlobalScope, plus the test-only unscoped row) are candidates, and
// the qualification runs through the same VisibleTo predicate Chain uses as its
// egress gate — here for a caller without a tenant, which is what a global
// surface is. Without that term one tenant-private row of higher priority
// steered every server-global consumer: the admin channel probe would measure a
// model no global caller can reach, and a query response could echo a foreign
// tenant's model name. A tenant-aware variant would need the tenant as a
// parameter and is deliberately NOT this function.
//
// For a chat role it is the model the request would carry (SentChatModel),
// as the answer of a question that was sent names it.
func (p *Pool) PrimaryModel(role string) string {
	snap := p.snap.Load()
	best := -1
	model := ""
	for i := range snap.backends {
		b := &snap.backends[i]
		if !VisibleTo(b.Scope, "") || !b.Enabled || !b.HasRole(role) || snap.disabledBy[b.ID] != "" {
			continue
		}
		if b.Priority > best {
			spec := b.ModelFor(role)
			m := spec.Model
			if slices.Contains(ChatRoles, role) {
				m = b.SentChatModel(spec)
			}
			if m != "" {
				best = b.Priority
				model = m
			}
		}
	}
	return model
}

// routeMarks snapshots, under one health lock, the RouteMark of each of the
// given backends at now: in cooldown; sitting out in its equal-priority
// group (the window a failure about the row's health opened, sitOutUntil,
// not yet over, and no cooldown — a cooled row is sorted behind the others
// anyway); busy (a busy answer's hint still running, whatever else holds).
func (p *Pool) routeMarks(list []Backend, now time.Time) map[string]RouteMark {
	marks := make(map[string]RouteMark, len(list))
	p.healthM.Lock()
	defer p.healthM.Unlock()
	for i := range list {
		h, ok := p.health[list[i].ID]
		if !ok {
			continue
		}
		var m RouteMark
		switch {
		case h.cooldownUntil.After(now):
			m.Cooled = true
		case h.sitOutUntil.After(now):
			m.SitsOut = true
		}
		m.Busy = h.busyUntil.After(now)
		marks[list[i].ID] = m
	}
	return marks
}

// failBackoffCap bounds the doubling of ReportFailure — the back-off, never
// the class cooldown itself.
const failBackoffCap = 10 * time.Minute

// ReportFailure records one failed attempt: class cooldown (doubled after
// ≥3 consecutive fails up to 10 minutes — cheap backoff, no circuit breaker
// state machine), the sanitized error class and, for a failure about the
// row's health (sitsOutAfter), the sit-out window (sitOutFor of the streak;
// a request-specific failure leaves a running window as it is). The
// doubling never shortens a class cooldown longer than its cap (W02-11):
// billing and no_providers keep their hour, auth its 15 minutes, a peer's
// spent quota its full Retry-After (design/06 K-06-26). Full error strings
// (URLs, provider bodies) exist in slog only — never here, never in status.
//
// A busy answer (ClassBusy: a ctx peer refused admission) is no failure: it
// sets the row's busy hint for its Retry-After (busyHintFor) and nothing
// else — no streak, no cooldown, no sit-out, no error class (design/04
// §4.4, F-W10).
//
// A refusal for want of the row's key (ClassKeyUnresolved) also starts a
// reload of the pool (ReloadForKey), and its cooldown lasts until the next
// one may start (keyCooldown). One that comes in when the snapshot has the
// key already — an attempt of the same burst, sent before the reload — is
// dropped: it says nothing about the row as it is now, and its cooldown would
// keep a healed row behind the others.
func (p *Pool) ReportFailure(backendID string, class ErrClass, retryAfter time.Duration) {
	if !class.Reports() {
		// A loop or a cancel says nothing about the row (ErrClass.Reports):
		// a reporter that hands one over anyway leaves no trace.
		return
	}
	p.healthM.Lock()
	defer p.healthM.Unlock()
	if class == ClassKeyUnresolved {
		// Under healthM, as the swap of the snapshot (publish): a reload that
		// brings the key comes before this look, or it ends the cooldown set
		// below.
		if b, ok := p.rowByID(backendID); ok {
			if !b.KeyUnresolved() {
				return
			}
			p.startKeyReload(&b)
		}
	}
	h := p.healthOf(backendID)
	if class == ClassBusy {
		h.busyUntil = time.Now().Add(busyHintFor(retryAfter))
		return
	}
	h.consecutiveFails++
	h.lastErrClass = class
	h.lastErrAt = time.Now()
	if sitsOutAfter(class) {
		h.sitOutUntil = h.lastErrAt.Add(sitOutFor(h.consecutiveFails))
	}
	cd := class.Cooldown(retryAfter)
	if class == ClassKeyUnresolved {
		h.cooldownUntil, h.keyCooled = keyCooldown(h, h.lastErrAt), true
		return
	}
	if h.consecutiveFails >= 3 && cd > 0 {
		cd = max(cd, min(2*cd, failBackoffCap))
	}
	if cd > 0 {
		h.cooldownUntil = time.Now().Add(cd)
		h.keyCooled = false
	}
}

// ReportSuccess clears the failure streak, the cooldown and the sit-out and
// stamps lastOK.
func (p *Pool) ReportSuccess(backendID string) {
	p.healthM.Lock()
	defer p.healthM.Unlock()
	h := p.healthOf(backendID)
	h.consecutiveFails = 0
	h.cooldownUntil = time.Time{}
	h.sitOutUntil = time.Time{}
	h.keyCooled = false
	h.lastOK = time.Now()
	// A self-loop mark is not touched here: a 2xx answer that names this
	// instance is the proof itself, and its take-back reads the answer
	// (NoteServed, fedhop.Observe), not the walker's report of it.
}

// BackendStatus is the per-backend detail for the ADMIN-GATED backend-list
// and the anonymous /health aggregation (which only ever consumes the role
// reachability, never names). LastErrorClass is the sanitized ErrClass
// string — URLs and provider bodies never reach this struct.
type BackendStatus struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Trust          Trust    `json:"trust"`
	Locality       string   `json:"locality"`
	Roles          []string `json:"roles"`
	Priority       int      `json:"priority"`
	Enabled        bool     `json:"enabled"`
	EffectiveState string   `json:"effective_state"` // active|disabled|profile-disabled|cooldown
	// DisabledByProfiles names the ACTIVE disable-profiles that contain this
	// backend (092, U01-W2), sorted; empty/omitted when none. Independent of
	// EffectiveState — it is populated even when `disabled` (enabled=false) wins
	// the precedence, so the admin surface still sees the profile membership.
	DisabledByProfiles []string `json:"disabled_by_profiles,omitempty"`
	CooldownRemaining  int      `json:"cooldown_remaining_s"`
	// BusyRemaining is how long the row's busy hint still runs (seconds,
	// rounded down; omitted when none): its peer answered busy, and its
	// group's choice passes it over while an equal row is free (F-W10).
	BusyRemaining int `json:"busy_remaining_s,omitempty"`
	// SelfLoopRemaining is how long the row stays out of every chain after
	// it proved to lead back to this instance (seconds, rounded down;
	// omitted when it does not; hint HintSelfLoop) — failover.Loops.
	SelfLoopRemaining int    `json:"self_loop_remaining_s,omitempty"`
	ConsecutiveFails  int    `json:"consecutive_fails"`
	LastErrorClass    string `json:"last_error_class,omitempty"`
	LastOK            string `json:"last_ok,omitempty"`
	// Hints are machine codes of what the wire learned about the row and the
	// admin should act on (F-W4: HintAnswersAsCtxInstance); omitted when none.
	// Codes only — no instance id, no URL.
	Hints []string `json:"hints,omitempty"`
	// KeyReloads counts the pool reloads started since the start of the
	// process because the row was refused for want of its key (ReloadForKey);
	// omitted when none. HintKeyUnresolved says whether it lacks the key now.
	KeyReloads int `json:"key_reloads,omitempty"`
	// SharesLoad names per role of the row the other routable rows of its
	// scope with the same priority and the same model for that role: they
	// share the role's load with it (balance.md). FixedOrder names per role
	// the routable rows of its scope with the same priority and ANOTHER model
	// for the role: they are not interchangeable and keep the fixed order by
	// name. A row that resolves no model for a role is in neither, for that
	// role, on either side (the walkers skip it). Both omitted when empty;
	// both stay inside the row's scope, so a tenant-admin who sees the row
	// sees only rows it may see.
	SharesLoad map[string][]string `json:"shares_load,omitempty"`
	FixedOrder map[string][]string `json:"fixed_order,omitempty"`
}

// balanceNotes fills SharesLoad and FixedOrder of the rows of one snapshot:
// routable rows (enabled, not profile-disabled) only, and per role only rows
// that resolve a model for it — the walkers skip a row without one (the
// usable they hand to Balanced: llm.ChatChainVia, the embed walks, the /v1
// walk, the web chat), so it neither shares the role's load nor keeps an
// order with the rows that have one.
func balanceNotes(snap *snapshot, out []BackendStatus) {
	routable := func(b *Backend) bool { return b.Enabled && snap.disabledBy[b.ID] == "" }
	for i := range snap.backends {
		b := &snap.backends[i]
		if !routable(b) {
			continue
		}
		for _, role := range b.Roles {
			model := b.ModelFor(role).Model
			if model == "" {
				continue
			}
			for j := range snap.backends {
				o := &snap.backends[j]
				if j == i || !routable(o) || o.Scope != b.Scope || o.Priority != b.Priority || !o.HasRole(role) ||
					o.ModelFor(role).Model == "" {
					continue
				}
				if o.ModelFor(role).Model == model {
					if out[i].SharesLoad == nil {
						out[i].SharesLoad = map[string][]string{}
					}
					out[i].SharesLoad[role] = append(out[i].SharesLoad[role], o.Name)
				} else {
					if out[i].FixedOrder == nil {
						out[i].FixedOrder = map[string][]string{}
					}
					out[i].FixedOrder[role] = append(out[i].FixedOrder[role], o.Name)
				}
			}
		}
	}
}

// AdvisorySubjectPool and AdvisoryStateEmpty name the empty-pool advisory
// (design/02 §4.1c, A02-W4). Rendered as `backend_pool: empty`, they are the
// ONE named reason for "this pool holds no rows at all" — a state that becomes
// NORMAL once the seed path leaves the boot: a fresh install has an empty pool
// until someone seeds it, and nothing about that is a fault. It needs a name
// because the wire cannot otherwise tell it apart: an empty `backends` array
// reads identically whether the pool is empty or the section was never filled
// (the probeRow.State precedent, status_db.go).
//
// The pair belongs in the boot log and on the ADMIN-AUTHENTICATED status
// surface ONLY. It deliberately does NOT reach the public /health body:
// /health is unauthenticated, uncached and public (pingHost's doctrine,
// health.go), so a named "freshly provisioned, not yet configured" marker
// there would be an anonymous fingerprinting signal in exactly the window of
// weakest supervision. /health keeps its generic `unhealthy`.
const (
	AdvisorySubjectPool = "backend_pool"
	AdvisoryStateEmpty  = "empty"
)

// Status merges the current snapshot with live health for the admin surface.
func (p *Pool) Status() []BackendStatus {
	snap := p.snap.Load()
	now := time.Now()
	out := make([]BackendStatus, 0, len(snap.backends))
	p.healthM.Lock()
	defer p.healthM.Unlock()
	for i := range snap.backends {
		b := &snap.backends[i]
		s := BackendStatus{
			ID: b.ID, Name: b.Name, Trust: b.Trust, Locality: b.Locality,
			Roles: b.Roles, Priority: b.Priority, Enabled: b.Enabled,
			EffectiveState: "active",
		}
		// Precedence: disabled > profile-disabled > cooldown > active (092,
		// U01-W2 §4.2). profile-disabled is set first, then `disabled`
		// (enabled=false) overrides it; cooldown below only applies while the
		// state is still "active", so both stronger states suppress it.
		if names := snap.disabledBy[b.ID]; names != "" {
			s.DisabledByProfiles = strings.Split(names, ",")
			s.EffectiveState = "profile-disabled"
		}
		if !b.Enabled {
			s.EffectiveState = "disabled"
		}
		if h, ok := p.health[b.ID]; ok {
			s.ConsecutiveFails = h.consecutiveFails
			if h.lastErrClass != ClassOK && !h.lastErrAt.IsZero() {
				s.LastErrorClass = h.lastErrClass.String()
			}
			if !h.lastOK.IsZero() {
				s.LastOK = h.lastOK.UTC().Format(time.RFC3339)
			}
			if h.busyUntil.After(now) {
				s.BusyRemaining = int(h.busyUntil.Sub(now).Seconds())
			}
			if b.Enabled && s.EffectiveState == "active" && h.cooldownUntil.After(now) {
				s.EffectiveState = "cooldown"
				s.CooldownRemaining = int(time.Until(h.cooldownUntil).Seconds())
			}
			s.KeyReloads = h.keyReloads
			// The hint asks for the row to be registered as ctx — a ctx row
			// already is one (F-W5).
			if h.peerInstance != "" && b.ProviderClass != ProviderCtx {
				s.Hints = []string{HintAnswersAsCtxInstance}
			}
		}
		if left, out := p.selfLooped(b, now); out {
			s.Hints = append(s.Hints, HintSelfLoop)
			s.SelfLoopRemaining = int(left.Seconds())
		}
		if b.KeyUnresolved() {
			s.Hints = append(s.Hints, HintKeyUnresolved)
		}
		out = append(out, s)
	}
	balanceNotes(snap, out)
	return out
}

// warnUnresolvedPrompts logs, once per read of the row (Reload), each
// prompts pick of b's model_map that this binary's register cannot resolve:
// a body id it does not know, or a variant the body does not have — a row
// written with psql past validatePrompts, or a variant a later release
// removed. Such a pick is sent the body at call time without a word (llm's
// pick, SelectedVariants leaves it out), so the read is where it is said.
func warnUnresolvedPrompts(log *slog.Logger, b *Backend) {
	for _, role := range slices.Sorted(maps.Keys(b.ModelMap)) {
		picks := b.ModelMap[role].Prompts
		for _, id := range slices.Sorted(maps.Keys(picks)) {
			if _, ok := prompts.LookupVariant(id, picks[id]); ok {
				continue
			}
			reason := "the body has no variant of this name"
			if _, ok := prompts.Lookup(id); !ok {
				reason = "no prompt body has this id"
			}
			log.Warn("backends: model_map prompts pick unresolved on read — the row's calls of this body are sent the body; fix the row through backend-update",
				"backend", b.Name, "role", role, "prompt", id, "variant", picks[id], "reason", reason)
		}
	}
}
