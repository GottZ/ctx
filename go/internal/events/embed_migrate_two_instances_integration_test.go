//go:build integration

// Issue #650, point 1, through the production paths: the migration is created,
// started and confirmed on /api/manage, two ctxd instances (a scheduler and a
// backend pool each) run the arm's cycle over one database, and the verify gate
// runs in the cycle.
//
// to_backend moved from one address to another before the create; both answer
// to_model's name, each with a model of its own. Instance two never heard of
// the move and still holds the old address. Both instances find nothing
// stored: instance two runs its cycle while instance one's first block is on
// the wire. Then both end — a deploy, a crash — before their next cycle, and
// a third instance, on the row as it is, does the rest.
//
// Before migration 211 each of the two stored a first vector unchecked and
// remembered on its own that it had. With both gone nothing knew of it: the
// third instance was checked against the oldest vector alone, so was the
// confirm, and the swap put a column of two spaces into service.
//
// The test names nothing of 211, so it runs on the release before as well.
//
//	go test -tags=integration ./internal/events/ -run TestEmbedMigrateTwoInstancesStartInOneSpace -count=1 -v
package events_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	tiFromModel = "ti-embed"
	tiToModel   = "ti-embed-next"
	tiBackend   = "ti-target"
	tiPrefix    = "ti document: " // tiToModel's own document prefix
	tiTitle     = "ti block"      // the title every block of the test begins with
)

// tiSpace is an endpoint that routes by name: tiFromModel answers one vector,
// tiToModel the vector of the space seed — another one for a text without its
// document prefix, as an instruction-tuned model does —, any other name 404.
type tiSpace struct {
	url string
	// hold, when set, is called for a request that carries a block's text,
	// before it is answered.
	mu   sync.Mutex
	hold func()
}

func newTiSpace(t *testing.T, seed int) *tiSpace {
	t.Helper()
	sp := &tiSpace{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
			Input any    `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		s := map[string]int{tiFromModel: 1, tiToModel: seed}[req.Model]
		if s == 0 {
			http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
			return
		}
		sp.mu.Lock()
		hold := sp.hold
		sp.mu.Unlock()
		if hold != nil && strings.Contains(fmt.Sprint(req.Input), tiTitle) {
			hold()
		}
		texts, ok := req.Input.([]any)
		if !ok {
			texts = []any{req.Input}
		}
		if first, _ := texts[0].(string); req.Model == tiToModel && !strings.HasPrefix(first, tiPrefix) {
			s += 20
		}
		vec := make([]float64, 1024)
		for i := range vec {
			vec[i] = float64((i*s*7919)%13) - 6
		}
		out := make([][]float64, len(texts))
		for i := range out {
			out[i] = vec
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out, "prompt_eval_count": 3})
	}))
	t.Cleanup(srv.Close)
	sp.url = srv.URL
	return sp
}

// tiInstance is one ctxd process: its backend pool as it loaded the rows, and
// its scheduler.
type tiInstance struct {
	pool  *backends.Pool
	sched *events.Scheduler
}

func newTiInstance(t *testing.T, db *pgxpool.Pool) tiInstance {
	t.Helper()
	bp := backends.NewPool(db, nil)
	if err := bp.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	cs := config.NewStore(&config.Config{EmbedMigration: config.EmbedMigrationConfig{
		BatchPerCycle: 1, BackoffBase: time.Hour, BackoffCap: 24 * time.Hour}})
	s := events.NewScheduler(db, cs, bp, events.StartupConfig{})
	s.SetDispatcher(d)
	return tiInstance{pool: bp, sched: s}
}

// tiManage is POST /api/manage as a server admin sends it.
func tiManage(t *testing.T, db *pgxpool.Pool) func(action string, data map[string]any) (int, string) {
	t.Helper()
	ctx := context.Background()
	k, plain, err := store.CreateApiKey(ctx, db, "ti-admin", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE context_api_keys SET is_admin = true WHERE id = $1::uuid`, k.ID); err != nil {
		t.Fatal(err)
	}
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	h := handler.NewManageHandler(db, config.NewStore(&config.Config{}), nil, backends.NewPool(db, nil), nil, nil, nil, nil)
	h.SetAdmitter(d)
	r := chi.NewRouter()
	r.Use(handler.Auth(db))
	r.Post("/api/manage", h.HandleManage)
	return func(action string, data map[string]any) (int, string) {
		body, _ := json.Marshal(map[string]any{"action": "embed-migration-" + action, "data": data})
		req := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+plain)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
}

func TestEmbedMigrateTwoInstancesStartInOneSpace(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	db := testdb.SetupTestDB(t)
	manage := tiManage(t, db)
	must := func(action string, data map[string]any) {
		t.Helper()
		if code, body := manage(action, data); code != http.StatusOK {
			t.Fatalf("%s: %d %s", action, code, body)
		}
	}
	must("register", map[string]any{"model_key": tiFromModel, "family": "ti", "native_dims": 1024, "stored_dims": 1024})
	must("register", map[string]any{"model_key": tiToModel, "family": "ti", "native_dims": 1024, "stored_dims": 1024, "document_prefix": tiPrefix})
	must("calibrate", map[string]any{"model_key": tiToModel, "calibration": map[string]any{
		"guard": map[string]any{"threshold_duplicate": 0.995, "threshold_review": 0.935}, "source": "test fixture"}})

	before, now := newTiSpace(t, 5), newTiSpace(t, 2)
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.CreateBackend(ctx, tx, &backends.Backend{
		Name: tiBackend, Host: before.url, Protocol: backends.ProtocolOllama, ProviderClass: backends.ProviderGeneric,
		Trust: backends.TrustFull, Locality: backends.LocalityLocal, Roles: []string{backends.RoleEmbed}, Priority: 100,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: tiFromModel}, "embed": {Model: tiFromModel}, "embed_next": {Model: tiToModel}},
		Enabled:  true, Scope: backends.GlobalScope,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		b, err := store.UpsertBlock(ctx, db, "learnings", fmt.Sprintf("%s %d", tiTitle, i), fmt.Sprintf("content %d", i), nil, nil, "private", true, store.SensitivityWrite{}, "knowledge")
		if err != nil {
			t.Fatal(err)
		}
		old := make([]float32, 1024)
		old[i] = 1
		if err := store.StoreEmbedding(ctx, db, b.ID, tiFromModel, old); err != nil {
			t.Fatal(err)
		}
	}

	two := newTiInstance(t, db) // the row at its address of before
	if _, err := db.Exec(ctx, `UPDATE context_backends SET base_url = $1, updated_at = now() WHERE name = $2`, now.url, tiBackend); err != nil {
		t.Fatal(err)
	}
	one := newTiInstance(t, db)
	must("create", map[string]any{"from_model": tiFromModel, "to_model": tiToModel, "to_backend": tiBackend})
	must("resume", nil)

	// Instance one's first block is on the wire, found with nothing stored.
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	now.mu.Lock()
	now.hold = func() {
		once.Do(func() { close(reached) })
		select {
		case <-release:
		case <-time.After(time.Minute):
		}
	}
	now.mu.Unlock()
	done := make(chan struct{})
	go func() { defer close(done); one.sched.RunEmbedMigrationForTest(ctx) }()
	select {
	case <-reached:
	case <-done:
		t.Fatal("instance one's cycle ended without a block on the wire")
	case <-time.After(30 * time.Second):
		t.Fatal("instance one's block never reached its endpoint")
	}
	two.sched.RunEmbedMigrationForTest(ctx)
	close(release)
	<-done
	now.mu.Lock()
	now.hold = nil
	now.mu.Unlock()

	spaces := func(column string) (n int) {
		t.Helper()
		if err := db.QueryRow(ctx, `SELECT count(DISTINCT `+column+`::text) FROM context_blocks WHERE `+column+` IS NOT NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	state := func() (status, lastError, result string) {
		t.Helper()
		if err := db.QueryRow(ctx, `SELECT status, COALESCE(last_error, ''), COALESCE(verify_report->>'result', '') FROM context_embed_migrations`).
			Scan(&status, &lastError, &result); err != nil {
			t.Fatal(err)
		}
		return status, lastError, result
	}
	if n := spaces("embedding_next"); n != 1 {
		t.Errorf("the first cycles of the two instances stored vectors of %d spaces, want 1", n)
	}
	status, lastError, _ := state()
	if status != string(embedmigration.StatusPaused) || !strings.Contains(lastError, tiBackend) || !strings.Contains(lastError, "another space") {
		t.Errorf("after them: status %q, last_error %q; want paused, naming the row of the other space", status, lastError)
	}
	if code, body := manage("confirm", nil); code != http.StatusBadRequest {
		t.Errorf("confirm meanwhile: %d %s, want 400", code, body)
	}

	// Both processes are gone. The operator reads the pause, restarts instance
	// two and resumes; an instance on the row as it is does the rest.
	if status == string(embedmigration.StatusPaused) {
		must("resume", nil)
	}
	three := newTiInstance(t, db)
	for range 40 {
		three.sched.RunEmbedMigrationForTest(ctx)
		if status, lastError, result := state(); status == string(embedmigration.StatusPaused) {
			t.Fatalf("the rest of the migration paused: %s", lastError)
		} else if result != "" {
			break
		}
	}
	if status, _, result := state(); status != string(embedmigration.StatusVerifying) || result != "green" {
		t.Fatalf("after the rest: status %q, verify %q; want verifying and green", status, result)
	}
	code, body := manage("confirm", nil)
	if n := spaces("embedding"); code == http.StatusOK && n != 1 {
		t.Errorf("the confirm went through, and the serving column holds vectors of %d spaces", n)
	}
	if code != http.StatusOK {
		t.Errorf("confirm: %d %s", code, body)
	}
}
