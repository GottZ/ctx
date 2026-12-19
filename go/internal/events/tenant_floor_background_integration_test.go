//go:build integration

// Issue #750: a tenant's sensitivity floor holds in the background, at
// whichever of its scopes the row sits. Since #747 the query path folds every
// row a tenant keeps on pool.scope_sensitivity_floor; the background read the
// floor of the configuration it resolves for the iterated tenant alone (its
// first owned scope, _global for the default tenant). A tenant admin writes a
// setting at its key's home scope, so a row there held on the query path and
// not in the embed arm, the dream loop (its inline backfill and its cycle),
// the guard verdicts, and, for pool.llm_audit_min_sensitivity, the
// sensitivity audit.
//
// Fixture: tenant tfb owns tfb:a (its first scope, the configuration the
// background resolves), tfb:m and tfb:x. Its tenant admin (home tfb:m, not a
// server admin) floors tfb:x to internal through PUT /api/settings, so the row
// lands at tfb:m. The default tenant's admin (home private, not a server
// admin) floors private the same way, so that row lands at private and not
// at _global. Blocks are written through store.UpsertBlock, public; the
// configurations are the production config.Store with the production tenant
// overlay; the tenant list is the production one. Every backend takes public
// only. Each place runs as Run starts it, and the test reads what a backend
// received on the wire, or the level the audit stored.
//
// Each place runs twice: as is, and with the generation of tfb:m (the scope
// of tfb's row) failing to build. Then tfb sends nothing in that round, not
// even its unfloored blocks, and the default tenant goes on.
//
// RED before the fix (origin/root): in every place the floored blocks of
// tfb:x and private reach the public backend (the audit stores internal
// instead of personal), and in the failing runs tfb's blocks go out as well.
//
//	go test -tags=integration ./internal/events/ -run TestTenantFloorHoldsInTheBackground -count=1 -v
package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	bgFirst   = "tfb:a" // tfb's first scope: the configuration the background resolves
	bgHome    = "tfb:m" // the home scope of tfb's tenant admin, where its rows land
	bgFloored = "tfb:x" // the scope tfb's floor raises
	bgLoose   = "tfc:a" // the one scope of tenant tfc, which has no rows

	// The two keys, as the settings API names them (settings.ScopeFloorKey,
	// settings.AuditMinKey; spelled out so the test runs on the base as well).
	bgFloorKey    = "pool.scope_sensitivity_floor"
	bgAuditMinKey = "pool.llm_audit_min_sensitivity"
)

// bgWire is every backend of the test: /api/embed answers a vector per
// input, /api/chat a keyword list. Every body is recorded by path.
type bgWire struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies map[string][]string
}

func bgNewWire(t *testing.T) *bgWire {
	t.Helper()
	w := &bgWire{bodies: map[string][]string{}}
	vec := make([]float64, 1024)
	for i := range vec {
		vec[i] = float64((i % 2) * 2)
	}
	w.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		w.mu.Lock()
		w.bodies[req.URL.Path] = append(w.bodies[req.URL.Path], string(raw))
		w.mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		if req.URL.Path == "/api/embed" {
			var body struct {
				Input any `json:"input"`
			}
			_ = json.Unmarshal(raw, &body)
			n := 1
			if v, ok := body.Input.([]any); ok && len(v) > 0 {
				n = len(v)
			}
			vecs := make([][]float64, n)
			for i := range vecs {
				vecs[i] = vec
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"embeddings": vecs, "prompt_eval_count": 3})
			return
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"message": map[string]any{"role": "assistant", "content": `{"keywords":["floorwire","backgroundprobe","tenantrow","scopefloor","homescope"]}`},
			"done":    true, "eval_count": 1, "prompt_eval_count": 1,
		})
	}))
	t.Cleanup(w.srv.Close)
	return w
}

// got reports whether a body on path contains s.
func (w *bgWire) got(path, s string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, b := range w.bodies[path] {
		if strings.Contains(b, s) {
			return true
		}
	}
	return false
}

// rows are the backend rows of the wire, each taking public only.
func (w *bgWire) rows(roles ...string) []backends.Backend {
	var out []backends.Backend
	for _, role := range roles {
		out = append(out, backends.Backend{
			ID: "bg-" + role, Name: "bg-" + role, Host: w.srv.URL, Protocol: backends.ProtocolOllama,
			Trust: backends.TrustPublic, Locality: "lan", Roles: []string{role},
			ModelMap: map[string]backends.ModelSpec{"default": {Model: "bg-" + role}},
			Priority: 100, Enabled: true, NumCtx: 8192,
		})
	}
	return out
}

// bgFixture is one database with tenant tfb (three scopes), tenant tfc (one
// scope, no rows) and the default tenant, the configuration store as boot
// builds it, and the production settings router.
type bgFixture struct {
	pool   *pgxpool.Pool
	cs     *config.Store
	router http.Handler
	reg    *blocktype.Registry
	tenant string // tfb
	tfc    string
	// fail makes the generation of bgHome fail to build; builds counts the
	// overlay's builds of it while it fails.
	fail   atomic.Bool
	builds atomic.Int64
}

func bgSetup(t *testing.T, env ...string) *bgFixture {
	t.Helper()
	for _, v := range config.EnvVars() {
		t.Setenv(v, "")
	}
	t.Setenv(settings.EnvDisable, "")
	t.Setenv("CONTEXT_DB_PASSWORD", "bg-test-unused") // config.Validate requires it; nothing connects with it
	t.Setenv("CTX_READ_SCOPES", strings.Join([]string{"private", "shared", "work", bgFirst, bgHome, bgFloored, bgLoose}, ","))
	t.Setenv("CTX_DREAM_IDLE_WAIT", "1")
	t.Setenv("CTX_GUARD_VERDICT", guard.VerdictLLM)
	for i := 0; i+1 < len(env); i += 2 { // more of the environment: name, value pairs
		t.Setenv(env[i], env[i+1])
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	f := &bgFixture{pool: pool}

	tn, err := store.CreateTenant(ctx, pool, "tfb", "tfb")
	if err != nil {
		t.Fatal(err)
	}
	f.tenant = tn.ID
	// Assigned out of order: the configuration scope is the first in scope
	// order, not the first assigned.
	for _, sc := range []string{bgFloored, bgHome, bgFirst} {
		if _, err := store.AssignTenantScope(ctx, pool, tn.ID, sc, nil); err != nil {
			t.Fatal(err)
		}
	}
	tc, err := store.CreateTenant(ctx, pool, "tfc", "tfc")
	if err != nil {
		t.Fatal(err)
	}
	f.tfc = tc.ID
	if _, err := store.AssignTenantScope(ctx, pool, tc.ID, bgLoose, nil); err != nil {
		t.Fatal(err)
	}

	envCfg, envIssues := config.FromEnv()
	envIssues = append(envIssues, config.Validate(envCfg)...)
	if config.HasErrors(envIssues) {
		t.Fatalf("env fixture invalid: %v", envIssues)
	}
	f.cs = config.NewStore(envCfg)
	if err := settings.Reload(ctx, pool, f.cs); err != nil {
		t.Fatal(err)
	}
	ov := settings.TenantOverlay(pool)
	f.cs.SetOverlay(func(ctx context.Context, base *config.Config, scope string) (*config.Config, error) {
		if scope == bgHome && f.fail.Load() {
			f.builds.Add(1)
			return nil, errors.New("bg: injected build failure")
		}
		return ov(ctx, base, scope)
	})
	config.SetRequestScopeHook(handler.RequestTenantScope)
	t.Cleanup(func() { config.SetRequestScopeHook(nil) })
	r := chi.NewRouter()
	r.Use(handler.Auth(pool))
	handler.MountSettings(r, handler.NewSettingsHandler(pool, f.cs))
	f.router = r

	f.reg = blocktype.NewRegistry()
	f.reg.Boot(ctx, pool)
	if f.reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", f.reg.Health())
	}
	return f
}

// adminKey mints a key of tenantID with home scope home and the tenant role
// admin; it is not a server admin, so its settings writes land at home.
func (f *bgFixture) adminKey(t *testing.T, label, home, tenantID string) string {
	t.Helper()
	ctx := context.Background()
	k, plain, err := store.CreateApiKey(ctx, f.pool, label, home, nil, tenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE context_api_keys SET tenant_role = 'admin' WHERE id = $1::uuid`, k.ID); err != nil {
		t.Fatal(err)
	}
	return plain
}

// put writes key = value through PUT /api/settings with the key plain and
// asserts the row landed at wantScope.
func (f *bgFixture) put(t *testing.T, plain, key, value, wantScope string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"value": value})
	req := httptest.NewRequest(http.MethodPut, "/api/settings/"+key, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+plain)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT %s: status %d, body %s", key, rec.Code, rec.Body.String())
	}
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM context_settings WHERE key = $1 AND scope = $2`, key, wantScope).Scan(&n); err != nil || n != 1 {
		t.Fatalf("premise: the row of %s is not at %s (%d, %v)", key, wantScope, n, err)
	}
}

// floors writes the two floor rows: tfb's admin floors tfb:x (row at tfb:m),
// the default tenant's admin floors private (row at private).
func (f *bgFixture) floors(t *testing.T) {
	t.Helper()
	f.put(t, f.adminKey(t, "tfb-admin", bgHome, f.tenant), bgFloorKey, `{"`+bgFloored+`":"internal"}`, bgHome)
	f.put(t, f.adminKey(t, "default-admin", "private", store.DefaultTenantID), bgFloorKey, `{"private":"internal"}`, "private")
}

// failHome makes the generation of tfb:m fail from now on.
func (f *bgFixture) failHome() {
	f.fail.Store(true)
	f.cs.InvalidateTenant(bgHome)
}

// block writes a block through store.UpsertBlock and returns its id. vec, when
// set, becomes its vector.
func (f *bgFixture) block(t *testing.T, scope, title string, sens store.SensitivityWrite, vec []float32) string {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), f.pool, "learnings", title,
		"ordinary prose of "+title+", nothing sensitive in it", nil, nil, scope, true, sens, "")
	if err != nil {
		t.Fatal(err)
	}
	if vec != nil {
		if err := store.StoreEmbedding(context.Background(), f.pool, b.ID, "bg-embed", vec); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(5 * time.Millisecond) // the next block is younger: the oldest-first picks take them in order
	return b.ID
}

var bgPublic = store.SensitivityWrite{Value: backends.SensPublic, Manual: true}

// scheduler is the production scheduler over the fixture with the wire's
// rows for roles.
func (f *bgFixture) scheduler(t *testing.T, w *bgWire, roles ...string) *events.Scheduler {
	t.Helper()
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(w.rows(roles...))
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	s := events.NewScheduler(f.pool, f.cs, bpool, events.StartupConfig{})
	s.SetDispatcher(d)
	s.SetBlocktypeRegistry(f.reg)
	return s
}

func (f *bgFixture) query(t *testing.T, sql string, args ...any) bool {
	t.Helper()
	var b bool
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&b); err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *bgFixture) embedded(t *testing.T, id string) bool {
	t.Helper()
	return f.query(t, `SELECT embedding IS NOT NULL FROM context_blocks WHERE id = $1::uuid`, id)
}

// picked reports whether the dream loop has picked the block.
func (f *bgFixture) picked(t *testing.T, id string) bool {
	t.Helper()
	return f.query(t, `SELECT dream_checked_at IS NOT NULL OR dream_cooldown_until IS NOT NULL FROM context_blocks WHERE id = $1::uuid`, id)
}

// runUntil runs loop until done holds or the bound passes, then for settle
// more, and stops it.
func runUntil(t *testing.T, loop func(context.Context), bound, settle time.Duration, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { loop(ctx); close(stopped) }()
	deadline := time.Now().Add(bound)
	for time.Now().Before(deadline) && !done() {
		time.Sleep(50 * time.Millisecond)
	}
	if !done() {
		t.Logf("the loop ran %s without reaching its end condition", bound)
	}
	time.Sleep(settle)
	cancel()
	<-stopped
}

func bgName(place string, failing bool) string {
	if failing {
		return place + "_row_generation_fails"
	}
	return place
}

// bgVec is a vector on axis i: blocks on one axis are near, on two far.
func bgVec(i int) []float32 {
	v := make([]float32, 1024)
	v[i] = 1
	return v
}

func TestTenantFloorHoldsInTheBackground(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}

	// 1. The embed arm.
	for _, failing := range []bool{false, true} {
		t.Run(bgName("embed_arm", failing), func(t *testing.T) {
			f, w := bgSetup(t), bgNewWire(t)
			floored := f.block(t, bgFloored, "bg arm floored tfb:x", bgPublic, nil)
			private := f.block(t, "private", "bg arm floored private", bgPublic, nil)
			first := f.block(t, bgFirst, "bg arm control tfb:a", bgPublic, nil)
			shared := f.block(t, "shared", "bg arm control shared", bgPublic, nil)
			f.floors(t)
			if failing {
				f.failHome()
			}
			s := f.scheduler(t, w, backends.RoleEmbed)
			runUntil(t, s.RunEmbedBackfillArmForTest, 30*time.Second, time.Second, func() bool {
				return f.embedded(t, shared) && (failing && f.builds.Load() > 0 || !failing && f.embedded(t, first))
			})
			if !w.got("/api/embed", "bg arm control shared") {
				t.Fatal("premise: the arm did not embed the default tenant's unfloored block")
			}
			for _, b := range []struct{ id, title string }{{floored, "bg arm floored tfb:x"}, {private, "bg arm floored private"}} {
				if w.got("/api/embed", b.title) || f.embedded(t, b.id) {
					t.Errorf("the public-only embed backend received %q, which its tenant floored to internal", b.title)
				}
			}
			if !failing && !w.got("/api/embed", "bg arm control tfb:a") {
				t.Error("premise: the arm did not embed tfb's unfloored block")
			}
			if failing {
				if f.builds.Load() == 0 {
					t.Fatal("premise: the arm never asked for the generation of tfb:m")
				}
				if w.got("/api/embed", "bg arm control tfb:a") || f.embedded(t, first) {
					t.Error("tfb's floor could not be read, and the arm embedded its block all the same")
				}
			}
		})
	}

	// 2 and 3. The dream loop: its inline backfill (blocks without a vector)
	// and its cycle (blocks with one).
	for _, failing := range []bool{false, true} {
		t.Run(bgName("dream_loop", failing), func(t *testing.T) {
			f, w := bgSetup(t), bgNewWire(t)
			type blk struct{ id, title string }
			mk := func(scope, title string, vec []float32) blk {
				return blk{f.block(t, scope, title, bgPublic, vec), title}
			}
			inFloored := mk(bgFloored, "bg inline floored tfb:x", nil)
			inPrivate := mk("private", "bg inline floored private", nil)
			inFirst := mk(bgFirst, "bg inline control tfb:a", nil)
			inShared := mk("shared", "bg inline control shared", nil)
			dFloored := mk(bgFloored, "bg cycle floored tfb:x", bgVec(1))
			dPrivate := mk("private", "bg cycle floored private", bgVec(2))
			dFirst := mk(bgFirst, "bg cycle control tfb:a", bgVec(3))
			dShared := mk("shared", "bg cycle control shared", bgVec(4))
			f.floors(t)
			if failing {
				f.failHome()
			}
			s := f.scheduler(t, w, backends.RoleEmbed, backends.RoleDream)
			runUntil(t, s.RunDreamLoopForTest, 90*time.Second, time.Second, func() bool {
				if !f.embedded(t, inShared.id) || !w.got("/api/chat", dShared.title) || !f.picked(t, dPrivate.id) {
					return false
				}
				if failing {
					return f.builds.Load() > 1
				}
				return f.embedded(t, inFirst.id) && w.got("/api/chat", dFirst.title) && f.picked(t, dFloored.id)
			})
			if !f.embedded(t, inShared.id) || !w.got("/api/chat", dShared.title) {
				t.Fatal("premise: the dream loop did not serve the default tenant's unfloored blocks")
			}
			for _, b := range []blk{inFloored, inPrivate} {
				if w.got("/api/embed", b.title) || f.embedded(t, b.id) {
					t.Errorf("inline backfill: the public-only embed backend received %q, which its tenant floored to internal", b.title)
				}
			}
			for _, b := range []blk{inFloored, inPrivate, dFloored, dPrivate} {
				if w.got("/api/chat", b.title) {
					t.Errorf("dream cycle: the public-only dream backend received %q, which its tenant floored to internal", b.title)
				}
			}
			if !failing {
				if !f.embedded(t, inFirst.id) || !w.got("/api/chat", dFirst.title) || !f.picked(t, dFloored.id) {
					t.Error("premise: the dream loop did not serve tfb (its unfloored blocks, and a pick of its floored one)")
				}
				return
			}
			if f.builds.Load() == 0 {
				t.Fatal("premise: the dream loop never asked for the generation of tfb:m")
			}
			if w.got("/api/embed", inFirst.title) || f.embedded(t, inFirst.id) || w.got("/api/chat", dFirst.title) || f.picked(t, dFirst.id) {
				t.Error("tfb's floor could not be read, and the dream loop served its blocks all the same")
			}
		})
	}

	// 4. The guard verdicts: near blocks in each scope, flagged by the guard
	// batch in llm mode; one verdict pass. A verdict's prompt shows the three
	// nearest neighbours of each block of the pair, from every scope of its
	// tenant: the unfloored scopes hold five near blocks, so their neighbours
	// are their own and their verdicts may go to a public backend.
	for _, failing := range []bool{false, true} {
		t.Run(bgName("guard_verdicts", failing), func(t *testing.T) {
			f, w := bgSetup(t), bgNewWire(t)
			for i, c := range []struct {
				scope string
				n     int
			}{{bgFloored, 2}, {"private", 2}, {bgFirst, 5}, {"shared", 5}} {
				for j := range c.n {
					f.block(t, c.scope, fmt.Sprintf("bg guard %s near block %d", c.scope, j), bgPublic, bgVec(10+i))
				}
			}
			if _, err := guard.RunGuardBatch(context.Background(), f.pool, f.reg.Snapshot(), 100,
				guard.Search{EfSearch: 800, ExactMaxCandidates: 400, LLMVerdict: true}); err != nil {
				t.Fatal(err)
			}
			for _, sc := range []string{bgFloored, "private", bgFirst, "shared"} {
				if !f.query(t, `SELECT count(*) >= 2 FROM context_blocks WHERE guard_status = 'needs_review' AND scope = $1`, sc) {
					t.Fatalf("premise: the guard batch flagged no pair of %s for the verdict", sc)
				}
			}
			f.floors(t)
			if failing {
				f.failHome()
			}
			s := f.scheduler(t, w, backends.RoleEmbed, backends.RoleDream)
			s.RunGuardVerdictsForTest(context.Background())
			if !w.got("/api/chat", "bg guard shared") {
				t.Fatal("premise: the verdict pass did not judge the default tenant's unfloored pair")
			}
			for _, sc := range []string{bgFloored, "private"} {
				if w.got("/api/chat", "bg guard "+sc+" ") {
					t.Errorf("the public-only dream backend received the pair of %s, which its tenant floored to internal", sc)
				}
				if failing && sc == bgFloored {
					continue
				}
				// The pass reached the floored pairs and deferred them for want
				// of a backend: the absence above is not a pass that never
				// picked them.
				if !f.query(t, `SELECT bool_and(metadata->>'guard_verdict_deferred' = 'no_backend') FROM context_blocks
					WHERE guard_status = 'needs_review' AND scope = $1`, sc) {
					t.Errorf("premise: the verdict pass did not reach the floored pairs of %s (no no_backend deferral)", sc)
				}
			}
			if !failing && !w.got("/api/chat", "bg guard "+bgFirst+" ") {
				t.Error("premise: the verdict pass did not judge tfb's unfloored pair")
			}
			if failing {
				if f.builds.Load() == 0 {
					t.Fatal("premise: the verdict pass never asked for the generation of tfb:m")
				}
				if w.got("/api/chat", "bg guard "+bgFirst+" ") {
					t.Error("tfb's floor could not be read, and the verdict pass judged its pair all the same")
				}
			}
		})
	}

	// 5. pool.llm_audit_min_sensitivity: the audit stores the model's verdict
	// (internal: no credentials, nothing personal) raised to the tenant's
	// floor. tfc has no rows: its block takes the verdict as it is.
	for _, failing := range []bool{false, true} {
		t.Run(bgName("audit_floor", failing), func(t *testing.T) {
			f := bgSetup(t)
			tfb := f.block(t, bgFirst, "bg audit tfb", store.SensitivityWrite{}, nil)
			dflt := f.block(t, "private", "bg audit private", store.SensitivityWrite{}, nil)
			loose := f.block(t, bgLoose, "bg audit tfc", store.SensitivityWrite{}, nil)
			for _, id := range []string{tfb, dflt, loose} {
				if !f.query(t, `SELECT sensitivity_source = 'default' FROM context_blocks WHERE id = $1::uuid`, id) {
					t.Fatal("premise: the block is not unclassified, the audit would not pick it")
				}
			}
			f.put(t, f.adminKey(t, "tfb-admin", bgHome, f.tenant), bgAuditMinKey, "personal", bgHome)
			f.put(t, f.adminKey(t, "default-admin", "private", store.DefaultTenantID), bgAuditMinKey, "personal", "private")
			if failing {
				f.failHome()
			}
			s := f.scheduler(t, bgNewWire(t))
			s.SetClassifyForTest(func(string, string) (bool, error) { return false, nil })
			if err := s.StartSensitivityAudit(false, 0); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(30 * time.Second)
			for s.SensitivityAuditStatus().Running && time.Now().Before(deadline) {
				time.Sleep(50 * time.Millisecond)
			}
			st := s.SensitivityAuditStatus()
			if st.Running || st.Aborted {
				t.Fatalf("audit did not finish: %+v", st)
			}
			level := func(id string) (string, string) {
				var sens, src string
				if err := f.pool.QueryRow(context.Background(),
					`SELECT sensitivity, sensitivity_source FROM context_blocks WHERE id = $1::uuid`, id).Scan(&sens, &src); err != nil {
					t.Fatal(err)
				}
				return sens, src
			}
			if sens, src := level(loose); sens != string(backends.SensInternal) || src != "llm-audit" {
				t.Fatalf("premise: tfc's block (no rows) stored %s from %s, want internal from llm-audit", sens, src)
			}
			if sens, _ := level(dflt); sens != string(backends.SensPersonal) {
				t.Errorf("the default tenant's block stored %s, want personal (its row at private)", sens)
			}
			sens, src := level(tfb)
			if !failing && sens != string(backends.SensPersonal) {
				t.Errorf("tfb's block stored %s, want personal (its row at tfb:m)", sens)
			}
			if failing {
				if f.builds.Load() == 0 {
					t.Fatal("premise: the audit never asked for the generation of tfb:m")
				}
				if src != "default" {
					t.Errorf("tfb's floor could not be read, and the audit stored %s from %s all the same", sens, src)
				}
				if !strings.Contains(st.LastError, "tenant floor") {
					t.Errorf("status %+v does not say why a tenant was skipped", st)
				}
			}
		})
	}
}
