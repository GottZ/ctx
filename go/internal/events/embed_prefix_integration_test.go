//go:build integration

// Harrier wave 1 — the instruction prefixes are the model's (migration 200),
// end to end over the production paths of a re-embed migration from a model
// with ctx's built-in prefixes (qwen3-embedding-8b, its register row of 114,
// both columns NULL) to one registered with prefixes of its own (a query
// prefix, no document prefix — the shape of the harrier card). A fake embed
// server records model and input of every wire call; the pool is a real
// Pool.Reload over the test database, so the register reaches the calls the
// way it does in ctxd.
//
// Paths per phase: the query embed (the call of POST /api/query: role embed,
// query side, through the cache), the dream keyword embed (the background
// chain's role, query side, through the cache), the scheduler backfill
// (backfillOneEmbedding: background chain, document side), the migration arm
// (runEmbedMigrationCycle: model_map key embed_next, document side) and the
// recall sampler's cache key (resolveRecallEmbedModel).
//
//   - before the migration: everything on the old model, built-in prefixes;
//   - during it: queries, keywords and the backfill still on the old model
//     with the built-in prefixes, the arm on the new model with its own
//     (document: none) — the two never mix;
//   - after the confirm: everything on the new model with its prefixes — the
//     background chain included (it runs on dream-embed);
//   - after the rollback: everything back on the old model and its prefixes.
//
// Plus the guards: a snapshot that predates the register row pauses the
// migration before a wire call, and a register write reaches the pool
// through the listener (entity context_embed_models).
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedPrefix -count=1 -v`.
package events

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"
)

const (
	prefixFromModel = "qwen3-embedding-8b" // 114's row, both prefixes NULL
	prefixToModel   = "e2e-card-prefixed"
	prefixToQuery   = "Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: "
	prefixBackend   = "e2e-embed"
)

func prefixStr(s string) *string { return &s }

// seedPrefixBackend is the live topology's shape: one _global lan row with
// both embed roles, explicit embed/dream-embed rows and the embed_next arming,
// through the production CreateBackend path.
func seedPrefixBackend(t *testing.T, pool *pgxpool.Pool, host string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b := &backends.Backend{
		Name: prefixBackend, Host: host, Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull,
		Locality: backends.LocalityLAN, Roles: []string{backends.RoleEmbed, backends.RoleDreamEmbed},
		ModelMap: map[string]backends.ModelSpec{
			"default":     {Model: prefixFromModel},
			"embed":       {Model: prefixFromModel},
			"dream-embed": {Model: prefixFromModel},
			"embed_next":  {Model: prefixToModel},
		},
		Enabled: true, Scope: backends.GlobalScope,
	}
	if _, err := store.CreateBackend(ctx, tx, b, nil); err != nil {
		t.Fatalf("create backend: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit backend: %v", err)
	}
}

// seedOldSpaceBlock inserts a block that carries a vector of the old model.
func seedOldSpaceBlock(t *testing.T, pool *pgxpool.Pool, title string, age time.Duration) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO context_blocks (category, title, content, scope, sensitivity, embedding, embed_model, created_at, updated_at)
		 VALUES ('learnings', $1, 'old-space content', 'shared', 'internal', $2, $3, now() - $4::interval, now())`,
		title, pgvec.NewVector(verifyUnitVec(uint64(len(title))*7+1)), prefixFromModel, age.String()); err != nil {
		t.Fatalf("seed block %s: %v", title, err)
	}
}

// seedPrefixPendingBlock inserts a block without a vector (the backfill's work).
// Each one is older than every block before it (age grows with n): the
// backfill picks the oldest pending block first, and a rollback leaves the
// block backfilled after the confirm pending again (its old-space column is
// empty) — the fresh one must still be the next pick.
func seedPrefixPendingBlock(t *testing.T, pool *pgxpool.Pool, title string, n int) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO context_blocks (category, title, content, scope, sensitivity, created_at, updated_at)
		 VALUES ('learnings', $1, 'pending content', 'shared', 'internal', now() - make_interval(days => 1000 + $2), now())`,
		title, n); err != nil {
		t.Fatalf("seed pending block %s: %v", title, err)
	}
}

type prefixHarness struct {
	t      *testing.T
	pool   *pgxpool.Pool
	srv    *migrateEmbedServer
	bpool  *backends.Pool
	d      *dispatch.Dispatcher
	s      *Scheduler
	seen   int
	phase  string
	nTexts int
}

// calls returns the wire calls since the last read.
func (h *prefixHarness) calls() []struct{ Model, Input string } {
	all := h.srv.recorded()
	out := all[h.seen:]
	h.seen = len(all)
	return out
}

func (h *prefixHarness) wantOne(path, model, input string) {
	h.t.Helper()
	got := h.calls()
	if len(got) != 1 || got[0].Model != model || got[0].Input != input {
		h.t.Errorf("%s / %s: wire calls = %q, want exactly one: model %q, input %q", h.phase, path, got, model, input)
	}
}

func (h *prefixHarness) uniq(kind string) string {
	h.nTexts++
	return kind + " " + h.phase + " " + strings.Repeat("x", h.nTexts)
}

// queryEmbed is the query path's call (handler/query.go): the embed role's
// chain, query side, through the cache.
func (h *prefixHarness) queryEmbed(wantModel, wantPrefix string) {
	h.t.Helper()
	chain, err := h.bpool.Chain(backends.RoleEmbed, backends.SensPublic, "")
	if err != nil {
		h.t.Fatalf("%s: embed chain: %v", h.phase, err)
	}
	text := h.uniq("question")
	adm := embedcache.Admission{Admitter: h.d, Class: dispatch.ClassInteractive}
	if _, _, _, wired, err := embedcache.EmbedChain(context.Background(), h.pool, chain, backends.RoleEmbed, text, embed.PrefixQuery, nil, adm); err != nil || !wired {
		h.t.Fatalf("%s: query embed: wired=%v err=%v", h.phase, wired, err)
	}
	h.wantOne("query embed", wantModel, wantPrefix+text)
}

// keywordEmbed is the dream keyword embed's call (dream/dream.go): the
// background chain (dream-embed here), query side, through the cache.
func (h *prefixHarness) keywordEmbed(wantModel, wantPrefix string) {
	h.t.Helper()
	router := backfillRouter(h.bpool, h.d)
	chain, role, err := router.EmbedChain(backends.SensPublic)
	if err != nil {
		h.t.Fatalf("%s: background chain: %v", h.phase, err)
	}
	if role != backends.RoleDreamEmbed {
		h.t.Fatalf("%s: background chain role = %q, want dream-embed", h.phase, role)
	}
	kw := h.uniq("keyword")
	if _, _, _, wired, err := embedcache.EmbedChain(context.Background(), h.pool, chain, role, kw, embed.PrefixQuery, nil, router.EmbedAdmit()); err != nil || !wired {
		h.t.Fatalf("%s: keyword embed: wired=%v err=%v", h.phase, wired, err)
	}
	h.wantOne("dream keyword embed", wantModel, wantPrefix+kw)
}

// backfill runs the scheduler's backfill on one fresh pending block.
func (h *prefixHarness) backfill(wantModel, wantPrefix string) {
	h.t.Helper()
	title := h.uniq("pending")
	seedPrefixPendingBlock(h.t, h.pool, title, h.nTexts)
	ok, err := h.s.backfillOneEmbedding(context.Background(), backfillRouter(h.bpool, h.d), &config.Config{}, nil)
	if err != nil || !ok {
		h.t.Fatalf("%s: backfill: ok=%v err=%v", h.phase, ok, err)
	}
	h.wantOne("scheduler backfill", wantModel, wantPrefix+title+"\n\npending content")
	var model string
	if err := h.pool.QueryRow(context.Background(), `SELECT embed_model FROM context_blocks WHERE title = $1`, title).Scan(&model); err != nil {
		h.t.Fatalf("%s: read backfilled block: %v", h.phase, err)
	}
	if model != wantModel {
		h.t.Errorf("%s: backfilled block embed_model = %q, want %q", h.phase, model, wantModel)
	}
}

// recallKey checks what the recall sampler would join the cache on.
func (h *prefixHarness) recallKey(wantModel, wantPrefix string) {
	h.t.Helper()
	model, prefix := h.s.resolveRecallEmbedModel(&config.Config{})
	if model != wantModel || prefix != wantPrefix {
		h.t.Errorf("%s: recall sampler joins on (%q, %q), want (%q, %q)", h.phase, model, prefix, wantModel, wantPrefix)
	}
}

func (h *prefixHarness) everyPath(wantModel, queryPrefix, docPrefix string) {
	h.t.Helper()
	h.queryEmbed(wantModel, queryPrefix)
	h.keywordEmbed(wantModel, queryPrefix)
	h.backfill(wantModel, docPrefix)
	h.recallKey(wantModel, queryPrefix)
}

func TestEmbedPrefixMigrationEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	srv := newMigrateEmbedServer(t)
	seedPrefixBackend(t, pool, srv.srv.URL)
	if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
		ModelKey: prefixToModel, Family: "e2e", NativeDims: 1024, StoredDims: 1024,
		QueryPrefix: prefixStr(prefixToQuery), DocumentPrefix: prefixStr(""),
	}, nil); err != nil {
		t.Fatalf("register %s: %v", prefixToModel, err)
	}
	// Register, then calibrate: the confirm refuses a model without one
	// (migration 202).
	if err := embedmigration.SetCalibration(ctx, pool, prefixToModel, &embedmigration.Calibration{
		Guard: &embedmigration.GuardCalibration{ThresholdDuplicate: 0.995, ThresholdReview: 0.935}}); err != nil {
		t.Fatalf("calibrate %s: %v", prefixToModel, err)
	}
	bpool := backends.NewPool(pool, nil)
	if err := bpool.Reload(ctx); err != nil {
		t.Fatalf("pool reload: %v", err)
	}
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	dispatch.SetPrincipalHook(func(context.Context) dispatch.Principal {
		return dispatch.Principal{ApiKeyID: "k1", TenantID: "t1", HomeScope: "shared"}
	})
	t.Cleanup(func() { dispatch.SetPrincipalHook(nil) })
	s := NewScheduler(pool, config.NewStore(&config.Config{}), bpool, StartupConfig{})
	s.embedVerifySync = true
	h := &prefixHarness{t: t, pool: pool, srv: srv, bpool: bpool, d: d, s: s}
	qBuiltin, dBuiltin := embed.PrefixQuery.Builtin(), embed.PrefixDocument.Builtin()

	for i := 0; i < 3; i++ {
		seedOldSpaceBlock(t, pool, "old-"+strings.Repeat("o", i+1), time.Duration(3-i)*time.Hour)
	}

	h.phase = "before"
	h.everyPath(prefixFromModel, qBuiltin, dBuiltin)

	// create on the lan row (the locality rule admits lan since wave 1) and
	// start.
	migID, err := embedmigration.Create(ctx, pool, embedmigration.CreateParams{
		FromModel: prefixFromModel, ToModel: prefixToModel, ToBackend: prefixBackend,
		Reference: func(context.Context, string) ([]float32, error) { return migReferenceVec(), nil },
	}, func() (uint64, error) { return 1 << 40, nil })
	if err != nil {
		t.Fatalf("create on a lan target: %v", err)
	}
	if err := embedmigration.Transition(ctx, pool, migID, embedmigration.StatusPending, embedmigration.StatusRunning,
		embedmigration.WithStartedAt()); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.phase = "during"
	h.everyPath(prefixFromModel, qBuiltin, dBuiltin)

	// The arm: every block with an old-space vector — the three seeded ones
	// and the two the backfill embedded meanwhile — goes out on the new
	// model with ITS document prefix: none.
	h.calls()
	for i := 0; i < 4; i++ {
		if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), verifyTestCfg()); err != nil {
			t.Fatalf("migration cycle %d: %v", i, err)
		}
	}
	armCalls := h.calls()
	if len(armCalls) != 5 {
		t.Fatalf("migration arm: %d wire calls, want 5 (3 seeded + 2 backfilled blocks): %q", len(armCalls), armCalls)
	}
	for _, c := range armCalls {
		if c.Model != prefixToModel || strings.HasPrefix(c.Input, "Instruct:") || !strings.Contains(c.Input, "\n\n") {
			t.Errorf("migration arm call %q: want model %q and the bare title+content (empty document prefix)", c, prefixToModel)
		}
	}
	var st struct {
		Status string
		Report []byte
	}
	if err := pool.QueryRow(ctx, `SELECT status, verify_report FROM context_embed_migrations WHERE id = $1::uuid`, migID).
		Scan(&st.Status, &st.Report); err != nil {
		t.Fatalf("read migration: %v", err)
	}
	var rep struct {
		Result string `json:"result"`
	}
	_ = json.Unmarshal(st.Report, &rep)
	if st.Status != "verifying" || rep.Result != verifyGreen {
		t.Fatalf("after the drain: status %q, verify %q (%s), want verifying + green", st.Status, rep.Result, st.Report)
	}

	// Still the old space for everything that serves, while the new one
	// waits for the confirm.
	h.phase = "verifying"
	h.queryEmbed(prefixFromModel, qBuiltin)
	h.keywordEmbed(prefixFromModel, qBuiltin)

	if _, err := ConfirmEmbedMigration(ctx, pool, bpool, migID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	h.phase = "after confirm"
	h.everyPath(prefixToModel, prefixToQuery, "")

	if _, err := RollbackEmbedMigration(ctx, pool, bpool, migID, "e2e prefix probe"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	h.phase = "after rollback"
	h.everyPath(prefixFromModel, qBuiltin, dBuiltin)
}

// TestEmbedPrefixGuardStaleSnapshot: a pool snapshot loaded before the target
// model's register row would embed every document under the built-in prefix
// and store it as the new model's. The guard pauses before a wire call.
func TestEmbedPrefixGuardStaleSnapshot(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	srv := newMigrateEmbedServer(t)
	seedPrefixBackend(t, pool, srv.srv.URL)
	bpool := backends.NewPool(pool, nil)
	if err := bpool.Reload(ctx); err != nil { // before the register write
		t.Fatalf("pool reload: %v", err)
	}
	if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
		ModelKey: prefixToModel, Family: "e2e", NativeDims: 1024, StoredDims: 1024,
		QueryPrefix: prefixStr(prefixToQuery), DocumentPrefix: prefixStr(""),
	}, nil); err != nil {
		t.Fatalf("register: %v", err)
	}
	seedOldSpaceBlock(t, pool, "guarded", time.Hour)
	migID, err := embedmigration.Create(ctx, pool, embedmigration.CreateParams{
		FromModel: prefixFromModel, ToModel: prefixToModel, ToBackend: prefixBackend,
		Reference: func(context.Context, string) ([]float32, error) { return migReferenceVec(), nil },
	}, func() (uint64, error) { return 1 << 40, nil })
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := embedmigration.Transition(ctx, pool, migID, embedmigration.StatusPending, embedmigration.StatusRunning,
		embedmigration.WithStartedAt()); err != nil {
		t.Fatalf("start: %v", err)
	}
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	s := NewScheduler(pool, config.NewStore(&config.Config{}), bpool, StartupConfig{})
	if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(8, 0)); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	st := readMigrationRow(t, pool, migID)
	if st.Status != "paused" || st.LastErr == nil || !strings.Contains(*st.LastErr, "register") {
		t.Errorf("status %q, last_error %v — want paused by the register guard", st.Status, st.LastErr)
	}
	if n := len(srv.recorded()); n != 0 {
		t.Errorf("wire calls = %d, want 0", n)
	}
	if n := countNextEmbedded(t, pool); n != 0 {
		t.Errorf("embedding_next rows = %d, want 0", n)
	}

	// The register write's notification reloads the pool; resumed, the arm
	// embeds under the registered (empty) document prefix.
	h := NewSettingsWriteHandler(pool, config.NewStore(&config.Config{}), bpool, nil)
	payload, _ := json.Marshal(map[string]string{"entity": "context_embed_models", "op": "INSERT"})
	if err := h.HandleNotification(ctx, &pgconn.Notification{Channel: channelSettingsWrite, Payload: string(payload)}, nil); err != nil {
		t.Fatalf("handle notification: %v", err)
	}
	if _, ok := bpool.Snapshot()[0].EmbedProfile(prefixToModel); !ok {
		t.Fatal("the register notification did not reload the pool")
	}
	if err := embedmigration.Transition(ctx, pool, migID, embedmigration.StatusPaused, embedmigration.StatusRunning); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if err := s.runEmbedMigrationCycle(ctx, backfillRouter(bpool, d), migCfg(8, 0)); err != nil {
		t.Fatalf("cycle after resume: %v", err)
	}
	got := srv.recorded()
	if len(got) != 1 || got[0].Model != prefixToModel || got[0].Input != "guarded\n\nold-space content" {
		t.Errorf("wire calls after resume = %q, want one bare document on %q", got, prefixToModel)
	}
}
