//go:build integration

// A tenant's pool.scope_sensitivity_floor holds for every reader of each of
// its scopes, at whichever of its scopes the row sits. A tenant admin writes a
// setting at its key's home scope (mutationScope), and the owner fold of the
// query path (backfillFloor: the embed backfill, and the annotation of the
// candidates before rerank and synthesis) read an owner's floor from the
// configuration at the tenant's first scope only (_global for the default
// tenant). A floor row at another of the tenant's scopes held for the keys
// with that home scope alone: another key of the same tenant, and a key of
// another tenant that reads the scope through a grant, sent the tenant's
// block on below the floor.
//
// Tenant tfr owns tfr:a (its first scope), tfr:m and tfr:x. Its tenant admin
// (home tfr:m) floors tfr:x to internal through PUT /api/settings, so the row
// lands at tfr:m. The default tenant's admin (home private, not a server
// admin) floors private the same way, so that row lands at private and not at
// _global. The blocks are written through store.UpsertBlock, the settings
// through the production router (MountSettings), and the configurations are
// the production config.Store with the production tenant overlay and
// request-scope hook. What the stage subtests read is the level the query
// path applies to a public block of the floored scope for the key: the
// caller's floor from the key's own configuration folded with the owners'
// (backfillFloor over the key's read scopes), with the background arm on and
// off. The wire subtests read what an embed backend and a synthesis backend
// received.
//
// RED before the fix: the stage subtests of the readers other_key_same_tenant,
// first_scope_key and granted_other_tenant (tenant tfr) and other_key_same_tenant,
// granted_other_tenant (default tenant), in both arm modes (the stage is
// public); contradicting_rows/lower_row_at_the_first_scope; and the wire
// subtests embed_other_key_same_tenant, embed_granted_other_tenant,
// embed_default_tenant_other_key (arm on and off) and
// synthesis_other_key_same_tenant (the block reached the backend). The others
// pass before and after: the controls that the query path reaches the block
// for each reader at all, the key whose home scope holds the row, a tenant
// with one scope, the strictest of two rows when it is the first scope's, and
// a floor on a scope the tenant does not own.
//
//	go test -tags=integration ./internal/handler/ -run TestTenantFloorHoldsForEveryKey -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	tfrFirst   = "tfr:a" // tenant tfr's first scope: the configuration the owner fold read
	tfrHome    = "tfr:m" // the home scope of tfr's tenant admin, where its floor row lands
	tfrFloored = "tfr:x" // the scope the floor raises
	tfrOther   = "tfo:o" // the home scope of a key of another tenant
	tfrOnly    = "tfs:only"
	tfrTitle   = "tfr block of the floored scope"
	tfrPrivate = "tfr block of the default tenant's private scope"
)

// tfrFixture is one database with tenant tfr (three scopes), tenant tfo (one
// scope, the reader through a grant) and the default tenant, the two tenant
// admins that write the floors, and the production settings router.
type tfrFixture struct {
	pool   *pgxpool.Pool
	reg    *blocktype.Registry
	api    *tenantAPI
	tenant string // tfr
	other  string // tfo
	admin  *auth.AuthResult
	defAdm *auth.AuthResult
}

func tfrSetup(t *testing.T) *tfrFixture {
	t.Helper()
	// The tenant overlay builds a generation from the environment and the
	// scope's rows, and the environment has to carry what the build requires.
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", reg.Health())
	}
	f := &tfrFixture{pool: pool, reg: reg}
	f.tenant = mintGateTenant(t, pool, "tfr")
	for _, s := range []string{tfrFirst, tfrHome, tfrFloored} {
		mintGateMapScope(t, pool, s, f.tenant)
	}
	f.other = mintGateTenant(t, pool, "tfo")
	mintGateMapScope(t, pool, tfrOther, f.other)
	f.admin = f.key(t, "tfr-admin", tfrHome, nil, f.tenant, auth.RoleAdmin)
	f.defAdm = f.key(t, "tfr-default-admin", "private", nil, store.DefaultTenantID, auth.RoleAdmin)
	if f.defAdm.IsServerAdmin() {
		t.Fatal("premise: the default tenant's admin is a server admin, its write would land at _global")
	}
	f.api = newTenantAPI(t, pool)
	config.SetRequestScopeHook(RequestTenantScope)
	t.Cleanup(func() { config.SetRequestScopeHook(nil) })

	for _, b := range []struct{ scope, title string }{{tfrFloored, tfrTitle}, {"private", tfrPrivate}} {
		if _, err := store.UpsertBlock(ctx, pool, "tfr", b.title, "body of "+b.title, nil, nil, b.scope, true,
			store.SensitivityWrite{Value: backends.SensPublic}, ""); err != nil {
			t.Fatalf("write %q: %v", b.title, err)
		}
	}
	return f
}

// key mints a key of tenantID with the tenant role role and authenticates
// it, so its read scopes carry every grant made before the call.
func (f *tfrFixture) key(t *testing.T, label, home string, allowed []string, tenantID string, role auth.Role) *auth.AuthResult {
	t.Helper()
	ctx := context.Background()
	k, plain, err := store.CreateApiKey(ctx, f.pool, label, home, allowed, tenantID)
	if err != nil {
		t.Fatalf("key %s: %v", label, err)
	}
	if role != auth.RoleMember {
		if _, err := f.pool.Exec(ctx, `UPDATE context_api_keys SET tenant_role = $2 WHERE id = $1::uuid`, k.ID, string(role)); err != nil {
			t.Fatalf("role of %s: %v", label, err)
		}
	}
	ar, err := auth.Authenticate(ctx, f.pool, plain)
	if err != nil || !ar.IsValid {
		t.Fatalf("authenticate %s: %v", label, err)
	}
	return ar
}

// grantedReader grants tenant tfo read on scope and returns a key of tfo
// that reads it.
func (f *tfrFixture) grantedReader(t *testing.T, scope string) *auth.AuthResult {
	t.Helper()
	if _, err := store.CreateTenantGrant(context.Background(), f.pool, f.other, scope, ""); err != nil {
		t.Fatalf("grant %s: %v", scope, err)
	}
	ar := f.key(t, "tfr-granted-"+scope, tfrOther, nil, f.other, auth.RoleMember)
	if !contains(ar.ReadScopes, scope) {
		t.Fatalf("premise: the granted key reads %v, want %s among them", ar.ReadScopes, scope)
	}
	return ar
}

// setFloor writes pool.scope_sensitivity_floor through PUT /api/settings as
// the tenant admin ar, with the confirm of a lowering, and asserts the row
// landed at wantScope.
func (f *tfrFixture) setFloor(t *testing.T, ar *auth.AuthResult, floor map[string]string, wantScope string) {
	t.Helper()
	inner, _ := json.Marshal(floor)
	body, _ := json.Marshal(map[string]any{"value": string(inner), "confirm_sensitivity_downgrade": true})
	rec := f.api.as(ar).do(t, http.MethodPut, "/api/settings/"+settings.ScopeFloorKey, string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT floor as %s: status %d, body %s", ar.HomeScope, rec.Code, rec.Body.String())
	}
	if _, ok := scopeRowValue(t, f.pool, settings.ScopeFloorKey, wantScope); !ok {
		t.Fatalf("premise: the floor row is not at %s", wantScope)
	}
}

// configStore is the production config.Store with the production tenant
// overlay over a base without floors, its background arm on or off.
func (f *tfrFixture) configStore(armOn bool) *config.Store {
	base := bw2Config()
	base.EmbedBackfill.SyncCap = 4
	base.Pool.DefaultQuerySensitivity = backends.SensPublic // as publicQuestions; a tenant's generation reads the row
	if armOn {
		base.EmbedBackfill.Interval = 15 * time.Second
	}
	cs := config.NewStore(base)
	cs.SetOverlay(settings.TenantOverlay(f.pool))
	return cs
}

// publicQuestions sets the operator's default level of a question to public. A
// test about the levels of the blocks asks its question at public, and no
// request goes below the _global value. A store that builds its base from the
// rows (lbStore) has to be made after it.
func (f *tfrFixture) publicQuestions(t *testing.T) {
	t.Helper()
	qlSetDefault(t, f.pool, store.GlobalScope, backends.SensPublic)
}

// askedPublic gives cs, a store of configStore, the base of a request that
// names public (qlNamedPublic). A key whose home scope has no row reads that
// base, its arm mode included; a generation built from rows has neither.
func askedPublic(t *testing.T, cs *config.Store) *config.Store {
	t.Helper()
	if err := cs.Replace(qlNamedPublic(t, cs.Snapshot())); err != nil {
		t.Fatal(err)
	}
	return cs
}

// stage is the level at which the query path sends a public block of scope
// on for the key ar: backfillFloor over the key's read scopes, with the
// caller's floor from the key's own configuration (SnapshotForRequest, as
// HandleQuery takes it). everyScope is the background arm off.
func (f *tfrFixture) stage(t *testing.T, ar *auth.AuthResult, scope string, everyScope bool) backends.Sensitivity {
	t.Helper()
	cs := f.configStore(!everyScope)
	keyCtx := context.WithValue(context.Background(), authResultKey, ar)
	h := NewQueryHandler(f.pool, cs, nil, nil, f.reg, nil)
	caller := cs.SnapshotForRequest(keyCtx).Pool.ScopeSensitivityFloor
	floor, err := h.backfillFloor(keyCtx, caller, ar.ReadScopes, everyScope)
	if err != nil {
		t.Fatalf("backfill floor for %s: %v", ar.HomeScope, err)
	}
	return floor.Apply(backends.SensPublic, scope)
}

// armModes names the two ways backfillFloor reads the floors.
var armModes = []struct {
	name       string
	everyScope bool
}{{"arm_on", false}, {"arm_off", true}}

// query runs one POST /api/query as ar against an embed backend of
// embedTrust and, when synthTrust is set, a synthesis backend of it, both on
// rec. It returns the decoded answer; the request has to answer 200.
func (f *tfrFixture) query(t *testing.T, rec *ownfRecorder, ar *auth.AuthResult, armOn bool, q string, embedTrust, synthTrust backends.Trust) map[string]any {
	t.Helper()
	f.publicQuestions(t)
	rows := []backends.Backend{
		{ID: "e", Name: "tfr-embed", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-embed", Trust: embedTrust, Enabled: true, Priority: 1,
			Roles: []string{backends.RoleEmbed}},
		{ID: "t", Name: "tfr-translate", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1,
			Roles: []string{backends.RoleTranslate}},
	}
	if synthTrust != "" {
		rows = append(rows, backends.Backend{ID: "s", Name: "tfr-synthesis", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
			Model: "test-chat", Trust: synthTrust, Enabled: true, Priority: 1,
			NumCtx: 8192, Roles: []string{backends.RoleSynthesis}})
	}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	h := NewQueryHandler(f.pool, askedPublic(t, f.configStore(armOn)), bpool, nil, f.reg, snapshotTestAdmitter(t))
	raw, _ := json.Marshal(map[string]any{"query": q, "synthesize": synthTrust != "", "sensitivity": "public"})
	keyCtx := context.WithValue(context.Background(), authResultKey, ar)
	req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).WithContext(keyCtx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleQuery(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("query as %s: status %d, body %s", ar.HomeScope, w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(w.Body.String())), &body); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return body
}

// embedded reports whether the block with this title has a vector.
func (f *tfrFixture) embedded(t *testing.T, title string) bool {
	t.Helper()
	var present bool
	if err := f.pool.QueryRow(context.Background(),
		`SELECT embedding IS NOT NULL FROM context_blocks WHERE title = $1`, title).Scan(&present); err != nil {
		t.Fatalf("read embedding state of %q: %v", title, err)
	}
	return present
}

func TestTenantFloorHoldsForEveryKey(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	internal := string(backends.SensInternal)

	// Tenant tfr: the row at tfr:m, not at tfr:a.
	t.Run("tenant_row_not_at_the_first_scope", func(t *testing.T) {
		f := tfrSetup(t)
		f.setFloor(t, f.admin, map[string]string{tfrFloored: internal}, tfrHome)
		granted := f.grantedReader(t, tfrFloored)
		readers := []struct {
			name string
			ar   *auth.AuthResult
		}{
			{"key_with_the_rows_home_scope", f.key(t, "tfr-m", tfrHome, []string{tfrFloored}, f.tenant, auth.RoleMember)},
			{"other_key_same_tenant", f.key(t, "tfr-x", tfrFloored, nil, f.tenant, auth.RoleMember)},
			{"first_scope_key", f.key(t, "tfr-a", tfrFirst, []string{tfrFloored}, f.tenant, auth.RoleMember)},
			{"granted_other_tenant", granted},
		}
		for _, r := range readers {
			for _, m := range armModes {
				if got := f.stage(t, r.ar, tfrFloored, m.everyScope); got != backends.SensInternal {
					t.Errorf("%s, %s: a public block of %s goes on at %s, want internal (the tenant's floor)", r.name, m.name, tfrFloored, got)
				}
			}
		}
	})

	// The default tenant: the row at private, not at _global.
	t.Run("default_tenant_row_not_at_global", func(t *testing.T) {
		f := tfrSetup(t)
		f.setFloor(t, f.defAdm, map[string]string{"private": internal}, "private")
		granted := f.grantedReader(t, "private")
		readers := []struct {
			name string
			ar   *auth.AuthResult
		}{
			{"key_with_the_rows_home_scope", f.key(t, "def-private", "private", nil, store.DefaultTenantID, auth.RoleMember)},
			{"other_key_same_tenant", f.key(t, "def-shared", "shared", []string{"private"}, store.DefaultTenantID, auth.RoleMember)},
			{"granted_other_tenant", granted},
		}
		for _, r := range readers {
			if !contains(r.ar.ReadScopes, "private") {
				t.Fatalf("premise: %s reads %v, want private among them", r.name, r.ar.ReadScopes)
			}
			for _, m := range armModes {
				if got := f.stage(t, r.ar, "private", m.everyScope); got != backends.SensInternal {
					t.Errorf("%s, %s: a public block of private goes on at %s, want internal (the default tenant's floor)", r.name, m.name, got)
				}
			}
		}
	})

	// Two rows of one tenant that disagree: the strictest holds, whichever
	// of them sits at the first scope.
	t.Run("contradicting_rows", func(t *testing.T) {
		for _, c := range []struct {
			name         string
			first, other backends.Sensitivity
			want         backends.Sensitivity
		}{
			{"lower_row_at_the_first_scope", backends.SensPublic, backends.SensInternal, backends.SensInternal},
			{"higher_row_at_the_first_scope", backends.SensCredentials, backends.SensInternal, backends.SensCredentials},
		} {
			t.Run(c.name, func(t *testing.T) {
				f := tfrSetup(t)
				firstAdmin := f.key(t, "tfr-admin-a", tfrFirst, nil, f.tenant, auth.RoleAdmin)
				f.setFloor(t, firstAdmin, map[string]string{tfrFloored: string(c.first)}, tfrFirst)
				f.setFloor(t, f.admin, map[string]string{tfrFloored: string(c.other)}, tfrHome)
				granted := f.grantedReader(t, tfrFloored)
				for _, r := range []*auth.AuthResult{
					f.key(t, "tfr-x", tfrFloored, nil, f.tenant, auth.RoleMember),
					f.key(t, "tfr-m", tfrHome, []string{tfrFloored}, f.tenant, auth.RoleMember),
					granted,
				} {
					for _, m := range armModes {
						if got := f.stage(t, r, tfrFloored, m.everyScope); got != c.want {
							t.Errorf("key with home %s, %s: stage %s, want %s (the stricter of %s and %s)", r.HomeScope, m.name, got, c.want, c.first, c.other)
						}
					}
				}
			})
		}
	})

	// A tenant with one scope: its row is at its first scope, as before.
	t.Run("tenant_with_one_scope_unchanged", func(t *testing.T) {
		f := tfrSetup(t)
		single := mintGateTenant(t, f.pool, "tfs")
		mintGateMapScope(t, f.pool, tfrOnly, single)
		adm := f.key(t, "tfs-admin", tfrOnly, nil, single, auth.RoleAdmin)
		f.setFloor(t, adm, map[string]string{tfrOnly: internal}, tfrOnly)
		granted := f.grantedReader(t, tfrOnly)
		for _, r := range []*auth.AuthResult{f.key(t, "tfs-own", tfrOnly, nil, single, auth.RoleMember), granted} {
			for _, m := range armModes {
				if got := f.stage(t, r, tfrOnly, m.everyScope); got != backends.SensInternal {
					t.Errorf("key with home %s, %s: stage %s, want internal", r.HomeScope, m.name, got)
				}
			}
		}
	})

	// A row at a non-first scope counts for the scopes its tenant owns only:
	// tfr flooring tfo's own scope does not raise tfo's block for tfo. The
	// tfo key reads tfr:x as well, so tfr's rows are read with the arm on too.
	t.Run("floor_of_a_scope_the_tenant_does_not_own", func(t *testing.T) {
		f := tfrSetup(t)
		f.setFloor(t, f.admin, map[string]string{tfrOther: string(backends.SensCredentials)}, tfrHome)
		own := f.grantedReader(t, tfrFloored)
		if !contains(own.ReadScopes, tfrOther) {
			t.Fatalf("premise: the tfo key reads %v, want %s among them", own.ReadScopes, tfrOther)
		}
		for _, m := range armModes {
			if got := f.stage(t, own, tfrOther, m.everyScope); got != backends.SensPublic {
				t.Errorf("%s: tfo's own block goes on at %s, want public: a tenant's floor on a scope it does not own raised it", m.name, got)
			}
		}
	})

	// On the wire: an embed backend that takes public only must not receive
	// the floored block. Each reader runs once without the floor as well,
	// which shows the query path reaches the block for that reader at all.
	embedReaders := []struct {
		name   string
		dflt   bool
		reader func(t *testing.T, f *tfrFixture) *auth.AuthResult
	}{
		{"other_key_same_tenant", false, func(t *testing.T, f *tfrFixture) *auth.AuthResult {
			return f.key(t, "tfr-x", tfrFloored, nil, f.tenant, auth.RoleMember)
		}},
		{"granted_other_tenant", false, func(t *testing.T, f *tfrFixture) *auth.AuthResult { return f.grantedReader(t, tfrFloored) }},
		{"default_tenant_other_key", true, func(t *testing.T, f *tfrFixture) *auth.AuthResult {
			return f.key(t, "def-shared", "shared", []string{"private"}, store.DefaultTenantID, auth.RoleMember)
		}},
	}
	for _, c := range embedReaders {
		for _, floor := range []bool{false, true} {
			for _, armOn := range []bool{true, false} {
				name := "embed_" + c.name
				if !floor {
					name = "embed_control_no_floor_" + c.name
				}
				if armOn {
					name += "_arm_on"
				} else {
					name += "_arm_off"
				}
				t.Run(name, func(t *testing.T) {
					f, rec := tfrSetup(t), ownfNewRecorder(t)
					title := tfrTitle
					if c.dflt {
						title = tfrPrivate
					}
					if floor && c.dflt {
						f.setFloor(t, f.defAdm, map[string]string{"private": internal}, "private")
					} else if floor {
						f.setFloor(t, f.admin, map[string]string{tfrFloored: internal}, tfrHome)
					}
					f.query(t, rec, c.reader(t, f), armOn, bw2GoldenQuery, backends.TrustPublic, "")
					reached := rec.received(title) || f.embedded(t, title)
					if !floor && !reached {
						t.Fatal("premise: without a floor the query path embeds the block for this reader")
					}
					if floor && reached {
						t.Errorf("a public-only embed backend received %q, which its tenant floored to internal", title)
					}
				})
			}
		}
	}

	// Rerank and synthesis choose their backend by the same fold: a
	// synthesis backend that takes public only must refuse the floored block
	// for another key of the same tenant. The embed backend takes internal, so
	// the block is a candidate.
	for _, floor := range []bool{false, true} {
		name := "synthesis_control_no_floor"
		if floor {
			name = "synthesis_other_key_same_tenant"
		}
		t.Run(name, func(t *testing.T) {
			f, rec := tfrSetup(t), ownfNewRecorder(t)
			if floor {
				f.setFloor(t, f.admin, map[string]string{tfrFloored: internal}, tfrHome)
			}
			reader := f.key(t, "tfr-x", tfrFloored, nil, f.tenant, auth.RoleMember)
			body := f.query(t, rec, reader, true, tfrTitle, backends.TrustNonPersonal, backends.TrustPublic)
			if !f.embedded(t, tfrTitle) {
				t.Fatalf("premise: the block has no vector, so the answer proves nothing: %v", body)
			}
			if !floor {
				if body["error_code"] != nil {
					t.Fatalf("without a floor the synthesis was refused: %v", body)
				}
				if srcs, _ := body["sources"].([]any); len(srcs) == 0 {
					t.Fatalf("premise: the answer names no source: %v", body)
				}
				return
			}
			if body["error_code"] != "no_eligible_backend" || body["required_sensitivity"] != internal {
				t.Errorf("answer %v: want no_eligible_backend at internal: the block went to a synthesis backend below its tenant's floor", body)
			}
		})
	}
}

// tfrWire records every request body the backends of the fail-closed test
// receive, by path: /api/embed answers a vector, /api/chat a fixed answer.
type tfrWire struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies map[string][]string
}

func tfrNewWire(t *testing.T) *tfrWire {
	t.Helper()
	r := &tfrWire{bodies: map[string][]string{}}
	vec := make([]float64, 1024)
	for i := range vec {
		vec[i] = float64((i % 2) * 2)
	}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies[req.URL.Path] = append(r.bodies[req.URL.Path], string(raw))
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Path == "/api/embed" {
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]any{"role": "assistant", "content": "database status"},
			"done":    true, "eval_count": 1, "prompt_eval_count": 1,
		})
	}))
	t.Cleanup(r.srv.Close)
	return r
}

// got reports whether a body on path contains s.
func (r *tfrWire) got(path, s string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, b := range r.bodies[path] {
		if strings.Contains(b, s) {
			return true
		}
	}
	return false
}

// TestTenantFloorFailsClosedWhenARowDoesNotBuild: the generation of the
// scope that holds the tenant's floor row (tfr:m) does not build. The query
// path then has no floor to apply and sends nothing on a lower one: the embed
// backfill skips the request, and rerank and synthesis see the candidates as
// credentials. With the arm on the fold reads the row through the owner's row
// scopes (settings.OwnerFloor), with the arm off through the rows beside the
// configurations (settings.OwnerFloorEveryScope). Both backends take public
// only, the block is public, its tenant floored it to internal.
//
// Taken over from the independent check of #747 (probe P11, issue #750): a
// fold that skips a row whose generation does not build (return err replaced
// by continue in eachOtherRow, the walk of foldOtherRows, or in
// foldRowsBesideTheConfigs) sent the block on at public, and every other test
// stayed green.
func TestTenantFloorFailsClosedWhenARowDoesNotBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const word = "quuxfloorprobe"
	for _, armOn := range []bool{true, false} {
		name := "row_generation_error"
		if !armOn {
			name += "_arm_off"
		}
		t.Run(name, func(t *testing.T) {
			f, rec := tfrSetup(t), tfrNewWire(t)
			f.publicQuestions(t)
			title := word + " block of " + tfrFloored
			if _, err := store.UpsertBlock(context.Background(), f.pool, "tfr", title, "body "+word+" "+title, nil, nil, tfrFloored, true,
				store.SensitivityWrite{Value: backends.SensPublic}, ""); err != nil {
				t.Fatal(err)
			}
			f.setFloor(t, f.admin, map[string]string{tfrFloored: string(backends.SensInternal)}, tfrHome)
			reader := f.key(t, "tfr-x", tfrFloored, nil, f.tenant, auth.RoleMember)

			var builds atomic.Int64
			cs := askedPublic(t, f.configStore(armOn))
			ov := settings.TenantOverlay(f.pool)
			cs.SetOverlay(func(ctx context.Context, base *config.Config, scope string) (*config.Config, error) {
				if scope == tfrHome {
					builds.Add(1)
					return nil, errors.New("tfr: injected build failure")
				}
				return ov(ctx, base, scope)
			})
			cs.Snapshot().EmbedBackfill.SyncBudget = 2 * time.Second
			bpool := backends.NewPool(nil, nil)
			bpool.SeedSnapshotForTest([]backends.Backend{
				{ID: "e", Name: "tfr-embed", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
					Model: "test-embed", Trust: backends.TrustPublic, Enabled: true, Priority: 1, Roles: []string{backends.RoleEmbed}},
				{ID: "t", Name: "tfr-translate", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
					Model: "test-chat", Trust: backends.TrustFull, Enabled: true, Priority: 1, Roles: []string{backends.RoleTranslate}},
				{ID: "s", Name: "tfr-synthesis", Host: rec.srv.URL, Protocol: backends.ProtocolOllama,
					Model: "test-chat", Trust: backends.TrustPublic, Enabled: true, Priority: 1, NumCtx: 8192, Roles: []string{backends.RoleSynthesis}},
			})
			h := NewQueryHandler(f.pool, cs, bpool, nil, f.reg, snapshotTestAdmitter(t))
			raw, _ := json.Marshal(map[string]any{"query": word, "synthesize": true, "sensitivity": "public"})
			keyCtx := context.WithValue(context.Background(), authResultKey, reader)
			req := httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).WithContext(keyCtx)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleQuery(w, req)
			t.Logf("status %d, body %s, builds of %s %d", w.Code, strings.TrimSpace(w.Body.String()), tfrHome, builds.Load())
			if builds.Load() == 0 {
				t.Fatalf("premise: the generation of %s was never asked for, the failure was not exercised", tfrHome)
			}
			if rec.got("/api/embed", title) || f.embedded(t, title) {
				t.Errorf("the public-only embed backend received %q although its tenant's floor could not be read", title)
			}
			if rec.got("/api/chat", title) {
				t.Errorf("the public-only synthesis backend received %q although its tenant's floor could not be read", title)
			}
			// The block was a candidate, and the annotation counted it as
			// credentials: the synthesis found no backend for it.
			if !strings.Contains(w.Body.String(), `"error_code":"no_eligible_backend"`) ||
				!strings.Contains(w.Body.String(), `"required_sensitivity":"credentials"`) {
				t.Errorf("answer %s: want no_eligible_backend at credentials (the candidates of an unreadable floor count as credentials)", strings.TrimSpace(w.Body.String()))
			}
		})
	}
}
