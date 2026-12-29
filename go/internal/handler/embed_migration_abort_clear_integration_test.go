//go:build integration

// What the abort of a store's first migration clears, and how (review of
// #807): never a vector of from_model's space under another name, in slices
// that stay when a later one fails, and never past a write that decides
// otherwise meanwhile. embed_migration_abort_unchecked_integration_test.go
// has the leftover the step is for.
//
//	go test -tags=integration ./internal/handler/ -run TestAbortClear -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	abortAlias  = "vendor/emc-embed" // emcFromModel under a provider's name
	abortOther  = "emc-edited-away"  // another registered model
	abortTenant = "emc-tenant"       // the model of a tenant's own row
)

// abortStore is a store in its first migration, with the three models above
// registered.
type abortStore struct {
	t    *testing.T
	pool *pgxpool.Pool
	h    *ManageHandler
	id   string // the migration
	n    int
}

func newAbortStore(t *testing.T) *abortStore {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	s := &abortStore{t: t, pool: pool, h: emcHandler(pool)}
	emcSeedModels(t, pool)
	emcSeedBackend(t, pool)
	for _, m := range []string{abortAlias, abortOther, abortTenant} {
		s.exec(`INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims) VALUES ($1, 'emc', 1024, 1024)`, m)
	}
	own := s.block("shared")
	if err := store.StoreEmbedding(context.Background(), pool, own, emcFromModel, abortVec()); err != nil {
		t.Fatal(err)
	}
	s.id, _ = s.create()["id"].(string)
	if s.id == "" {
		t.Fatal("fixture: no migration")
	}
	return s
}

func abortVec() []float32 {
	v := make([]float32, 1024)
	v[0] = 1
	return v
}

func (s *abortStore) exec(sql string, args ...any) {
	s.t.Helper()
	if _, err := s.pool.Exec(context.Background(), sql, args...); err != nil {
		s.t.Fatalf("%.80s: %v", sql, err)
	}
}

func (s *abortStore) block(scope string) string {
	s.t.Helper()
	s.n++
	var id string
	if err := s.pool.QueryRow(context.Background(), `INSERT INTO context_blocks (category, title, content, scope, sensitivity)
		VALUES ('learnings', 'block ' || $1::int, 'c', $2, 'internal') RETURNING id::text`, s.n, scope).Scan(&id); err != nil {
		s.t.Fatal(err)
	}
	return id
}

// left puts a vector labelled label on a new block of scope, past the check
// of the column's model: what a write beside the create leaves.
func (s *abortStore) left(scope, label string) string {
	s.t.Helper()
	id := s.block(scope)
	s.exec(`UPDATE context_blocks SET embedding = $2, embed_model = $3 WHERE id = $1`, id, pgvec.NewVector(abortVec()), label)
	return id
}

func (s *abortStore) label(id string) string {
	s.t.Helper()
	var l *string
	if err := s.pool.QueryRow(context.Background(), `SELECT embed_model FROM context_blocks WHERE id = $1 AND embedding IS NOT NULL`, id).Scan(&l); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ""
		}
		s.t.Fatal(err)
	}
	return *l
}

func (s *abortStore) count(label string) int {
	s.t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_blocks WHERE embedding IS NOT NULL AND embed_model = $1`, label).Scan(&n); err != nil {
		s.t.Fatal(err)
	}
	return n
}

func (s *abortStore) call(body map[string]any) map[string]any {
	s.t.Helper()
	rec := manageAdmin(s.t, s.h, body)
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		s.t.Fatalf("%v: %d %s", body["action"], rec.Code, rec.Body.String())
	}
	return m
}

func (s *abortStore) create() map[string]any {
	s.t.Helper()
	return s.call(map[string]any{"action": "embed-migration-create", "data": map[string]any{
		"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}})
}

// abort aborts the migration, or repeats the step on the aborted one.
func (s *abortStore) abort() map[string]any {
	s.t.Helper()
	m := s.call(map[string]any{"action": "embed-migration-abort", "id": s.id, "data": map[string]any{"reason": "test"}})
	if m["status"] != "aborted" {
		s.t.Fatalf("abort: %v", m)
	}
	return m
}

// proof is the metadata of a row whose model the equivalence probe measured
// against ref, both under the built-in prefixes.
func proof(model, ref string) map[string]any {
	return map[string]any{"embed_equivalence_verified": true, "embed_equivalence_proof": map[string]any{
		"model": model, "ref_model": ref, "min_cosine": 0.9999, "samples": 6,
		"prefixes": embedmigration.PrefixDigest(backends.EmbedProfile{}), "ref_prefixes": embedmigration.PrefixDigest(backends.EmbedProfile{})}}
}

// row writes an external embed row through the production write.
func (s *abortStore) row(name, scope, model string, metadata map[string]any) *backends.Backend {
	s.t.Helper()
	b := &backends.Backend{Name: name, Host: "https://" + name + ".example.com", Protocol: backends.ProtocolOpenAI,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull, Locality: backends.LocalityExternal,
		Roles: []string{backends.RoleEmbed}, ModelMap: map[string]backends.ModelSpec{"default": {Model: model}},
		Enabled: true, Scope: scope, Metadata: metadata}
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.CreateBackend(ctx, tx, b, nil); err != nil {
		s.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		s.t.Fatal(err)
	}
	return b
}

// A tenant's background embeds the blocks of every scope the tenant owns with
// the row homed in the first of them (events.backgroundTenantFor): the abort
// leaves such vectors in all of them. A row homed anywhere else — in another
// scope of the tenant, or in one of the default tenant, whose background runs
// under _global — writes the blocks of its own scope alone, and a vector under
// its label in a scope beside it is cleared.
func TestAbortClearKeepsWhatATenantsRowWrites(t *testing.T) {
	for _, c := range []struct {
		home        string
		kept, other string
	}{
		{"acme", "acme:notes", "shared"},
		{"acme:notes", "acme:notes", "acme"},
		{"private", "private", "shared"},
	} {
		t.Run("a row in "+c.home, func(t *testing.T) {
			s := newAbortStore(t)
			s.exec(`WITH t AS (INSERT INTO context_tenants (slug, display_name) VALUES ('acme', 'acme') RETURNING id)
				INSERT INTO context_tenant_scopes (scope, tenant_id) SELECT v, t.id FROM t, unnest(ARRAY['acme', 'acme:notes']) AS v`)
			s.row("tenant-own", c.home, abortTenant, map[string]any{"embed_equivalence_verified": true})
			home, kept, other := s.left(c.home, abortTenant), s.left(c.kept, abortTenant), s.left(c.other, abortTenant)
			m := s.abort()
			if m["unchecked_cleared"] != float64(1) || s.label(home) != abortTenant || s.label(kept) != abortTenant || s.label(other) != "" {
				t.Errorf("abort: %v, labels %q in %s, %q in %s and %q in %s — want only the last one cleared", m, s.label(home), c.home, s.label(kept), c.kept, s.label(other), c.other)
			}
		})
	}
}

// A registered alias of from_model whose row carries the equivalence proof
// writes into the column by right (store.checkServingSpace). Its vectors are
// right ones: the abort leaves them, with the row on or off, and the next
// create takes the column as it is.
func TestAbortClearKeepsAProvenAliasOfTheModel(t *testing.T) {
	s := newAbortStore(t)
	ctx := context.Background()
	alias := s.row("alias-row", backends.GlobalScope, abortAlias, proof(abortAlias, emcFromModel))
	for range 3 {
		if err := store.StoreEmbeddingFrom(ctx, s.pool, s.block("shared"), store.EmbeddingSourceOf(alias, backends.RoleEmbed), abortVec()); err != nil {
			t.Fatalf("the proven alias writes during the migration: %v", err)
		}
	}
	// A tenant's row of the same kind, switched off since: right vectors too.
	s.row("tenant-alias", "acme", abortTenant, proof(abortTenant, emcFromModel))
	s.exec(`UPDATE context_backends SET enabled = false WHERE name = 'tenant-alias'`)
	tenant, foreign := s.left("acme", abortTenant), s.left("shared", abortTenant)
	other := s.left("shared", abortOther)

	m := s.abort()
	if m["unchecked_cleared"] != float64(2) || s.label(other) != "" || s.label(foreign) != "" {
		t.Errorf("abort: %v, labels %q and %q — want the vector of another model and the one under the tenant's name outside its scope cleared", m, s.label(other), s.label(foreign))
	}
	if n := s.count(abortAlias); n != 3 {
		t.Errorf("%d vectors of the proven alias after the abort, want 3", n)
	}
	if got := s.label(tenant); got != abortTenant {
		t.Errorf("the tenant's proven vector carries %q after the abort, want %q", got, abortTenant)
	}
	s.exec(`UPDATE context_backends SET enabled = false WHERE name = 'alias-row'`)
	if m := s.abort(); m["unchecked_cleared"] != nil || s.count(abortAlias) != 3 {
		t.Errorf("the step again, the alias row switched off: %v, %d alias vectors — want nothing cleared", m, s.count(abortAlias))
	}
	s.exec(`UPDATE context_blocks SET embedding = NULL, embed_model = NULL WHERE id = $1`, tenant)
	if m := s.create(); m["success"] != true {
		t.Errorf("the next create beside the proven alias: %v, want it taken — the labels are of one space", m)
	}
}

// A proof holds for the prefixes it was measured under: once the alias embeds
// under others, its vectors are another space's.
func TestAbortClearTakesAnAliasUnderOtherPrefixes(t *testing.T) {
	s := newAbortStore(t)
	s.row("alias-row", backends.GlobalScope, abortAlias, proof(abortAlias, emcFromModel))
	id := s.left("shared", abortAlias)
	s.exec(`UPDATE context_embed_models SET document_prefix = 'passage: ' WHERE model_key = $1`, abortAlias)
	if m := s.abort(); m["unchecked_cleared"] != float64(1) || s.label(id) != "" {
		t.Errorf("abort: %v, label %q — want the vector cleared", m, s.label(id))
	}
}

// The step commits slice by slice: what a slice cleared stays when a later
// one fails, the answer says how far it came, and the abort repeated goes on
// from there.
func TestAbortClearGoesOnWhereItStopped(t *testing.T) {
	s := newAbortStore(t)
	slice := config.Defaults().EmbedMigration.BatchPerCycle
	blocks := slice + 1
	s.exec(`INSERT INTO context_blocks (category, title, content, scope, sensitivity, embedding, embed_model)
		SELECT 'learnings', 'left ' || i, 'c', 'shared', 'internal', $1, $2 FROM generate_series(1, $3::int) i`,
		pgvec.NewVector(abortVec()), abortOther, blocks)
	s.exec(`CREATE FUNCTION refuse_last() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'the last slice fails'; END $$`)
	var last string
	if err := s.pool.QueryRow(context.Background(), `SELECT id::text FROM context_blocks WHERE embed_model = $1 ORDER BY id DESC LIMIT 1`, abortOther).Scan(&last); err != nil {
		t.Fatal(err)
	}
	s.exec(`CREATE TRIGGER refuse_last BEFORE UPDATE ON context_blocks FOR EACH ROW WHEN (OLD.id = '` + last + `') EXECUTE FUNCTION refuse_last()`)

	m := s.abort()
	cleared, _ := m["unchecked_cleared"].(float64)
	if cleared != float64(slice) || s.count(abortOther) != 1 {
		t.Fatalf("a failure in the last slice: %v, %d vectors left — want the slice before it cleared and one left", m, s.count(abortOther))
	}
	if w := toJSON(m["warnings"]); !strings.Contains(w, fmt.Sprintf("%d of %d", slice, blocks)) || !strings.Contains(w, "abort the same migration again") {
		t.Errorf("warnings %s, want how far it came and the way on", w)
	}
	s.exec(`DROP TRIGGER refuse_last ON context_blocks`)
	if m := s.abort(); m["unchecked_cleared"] != float64(1) || m["warnings"] != nil || s.count(abortOther) != 0 {
		t.Errorf("the abort repeated: %v, %d vectors left — want the last one cleared", m, s.count(abortOther))
	}
}

// Vectors that come in behind the look are counted with it: what is left is
// never less than what the run had before it when it failed.
func TestAbortClearCountsWhatCameInBehindTheLook(t *testing.T) {
	s := newAbortStore(t)
	first, second, third := s.left("shared", abortOther), s.block("shared"), s.block("shared")
	// The clearing of the first one brings two more, and that of the last fails.
	s.exec(`CREATE FUNCTION behind_the_look() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF OLD.id = '` + third + `' THEN RAISE EXCEPTION 'the last one fails'; END IF;
		UPDATE context_blocks SET embedding = OLD.embedding, embed_model = OLD.embed_model WHERE id IN ('` + second + `', '` + third + `');
		RETURN NEW; END $$`)
	s.exec(`CREATE TRIGGER behind_the_look BEFORE UPDATE ON context_blocks FOR EACH ROW
		WHEN (OLD.embedding IS NOT NULL AND NEW.embedding IS NULL AND OLD.id <> '` + second + `') EXECUTE FUNCTION behind_the_look()`)
	s.exec(`UPDATE context_embed_migrations SET status = 'aborted', finished_at = now(), abort_reason = 'test'`)
	u, err := embedmigration.ClearUncheckedVectors(context.Background(), s.pool, s.id, 1)
	if err == nil || s.label(first) != "" || s.label(second) != "" || s.label(third) != abortOther {
		t.Fatalf("fixture: %+v, %v, labels %q %q %q", u, err, s.label(first), s.label(second), s.label(third))
	}
	if u.Total() != 2 || u.Found != 3 || u.Left != 1 {
		t.Errorf("cleared %d of %d, left %d — want 2 of 3 and 1", u.Total(), u.Found, u.Left)
	}
}

// A block another write holds is left out: the abort waits for no block while
// it holds the backend writes. The answer counts it.
func TestAbortClearPassesOverAHeldBlock(t *testing.T) {
	s := newAbortStore(t)
	ctx := context.Background()
	held, free := s.left("shared", abortOther), s.left("shared", abortOther)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM context_blocks WHERE id = $1 FOR UPDATE`, held); err != nil {
		t.Fatal(err)
	}
	// A block that a write only refers to (a link's foreign key) is not held.
	refs, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = refs.Rollback(ctx) }()
	if _, err := refs.Exec(ctx, `SELECT 1 FROM context_blocks WHERE id = $1 FOR KEY SHARE`, free); err != nil {
		t.Fatal(err)
	}
	m := s.abort()
	if m["unchecked_cleared"] != float64(1) || m["unchecked_left"] != float64(1) || s.label(free) != "" || s.label(held) != abortOther ||
		!strings.Contains(toJSON(m["warnings"]), "abort the same migration again") {
		t.Errorf("abort beside a held block: %v — want the free one cleared, the held one counted and the way to it", m)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if m := s.abort(); m["unchecked_cleared"] != float64(1) || m["unchecked_left"] != nil || m["warnings"] != nil {
		t.Errorf("the abort repeated: %v — want the one that was held cleared", m)
	}
}

// The step runs to its end without its client.
func TestAbortClearOutlivesItsClient(t *testing.T) {
	s := newAbortStore(t)
	id := s.left("shared", abortOther)
	// The clearing waits at the lock of its slice when the client goes.
	tx, err := s.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `LOCK TABLE context_backends IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), authResultKey, adminAR()))
	go func() {
		s.waitForLock()
		cancel()
		_ = tx.Rollback(context.Background())
	}()
	req := httptest.NewRequest(http.MethodPost, "/api/manage", strings.NewReader(`{"action":"embed-migration-abort","id":"`+s.id+`","data":{"reason":"test"}}`))
	s.h.HandleManage(httptest.NewRecorder(), req.WithContext(ctx))
	if got := s.label(id); got != "" {
		t.Errorf("label %q after a client that gave up, want the vector cleared", got)
	}
}

// waitForLock waits until a lock on context_backends is waited for, at most
// 4 s: the clearing gives up after 5.
func (s *abortStore) waitForLock() {
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		var n int
		if err := s.pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE NOT granted AND relation = 'context_backends'::regclass`).Scan(&n); err == nil && n > 0 {
			return
		}
	}
}

// A slice never takes more blocks than the default of the migration's bound,
// and fewer where the setting says so.
func TestAbortSlice(t *testing.T) {
	def := config.Defaults().EmbedMigration.BatchPerCycle
	for set, want := range map[int]int{0: def, 10: 10, def * 40: def} {
		cfg := &config.Config{}
		cfg.EmbedMigration.BatchPerCycle = set
		if got := NewManageHandler(nil, config.NewStore(cfg), nil, nil, nil, nil, nil, nil).abortSlice(context.Background()); got != want {
			t.Errorf("batch_per_cycle %d: slices of %d blocks, want %d", set, got, want)
		}
	}
}

// abortBeside runs the abort while tx holds a write on context_backends, and
// ends tx once the abort waits for it.
func (s *abortStore) abortBeside(tx pgx.Tx) map[string]any {
	s.t.Helper()
	ctx := context.Background()
	done := make(chan map[string]any, 1)
	go func() { done <- s.abort() }()
	s.waitForLock()
	if err := tx.Commit(ctx); err != nil {
		s.t.Fatal(err)
	}
	return <-done
}

// A tenant's embed row that is being switched on while the abort looks: its
// vector is the tenant's own by the time the abort would clear it.
func TestAbortClearSeesATenantRowSwitchedOnMeanwhile(t *testing.T) {
	s := newAbortStore(t)
	ctx := context.Background()
	b := s.row("tenant-embed", "acme", abortTenant, nil)
	s.exec(`UPDATE context_backends SET enabled = false WHERE name = 'tenant-embed'`)
	other := s.left("shared", abortOther)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE context_backends SET enabled = true WHERE name = 'tenant-embed'`); err != nil {
		t.Fatal(err)
	}
	fresh := s.block("acme")
	if err := store.StoreEmbeddingFrom(ctx, s.pool, fresh, store.EmbeddingSourceOf(b, backends.RoleEmbed), abortVec()); err != nil {
		t.Fatal(err)
	}
	m := s.abortBeside(tx)
	if m["unchecked_cleared"] != float64(1) || s.label(fresh) != abortTenant || s.label(other) != "" {
		t.Errorf("abort: %v, labels %q and %q — want the tenant's vector kept, the other one cleared", m, s.label(fresh), s.label(other))
	}
	if m["unchecked_left"] != nil || m["warnings"] != nil {
		t.Errorf("abort: %v — want nothing left: the tenant's vector is not one to clear", m)
	}
}

// A second abort that looked before a successor of the migration was created
// clears nothing after it: the column is the successor's.
func TestAbortClearLeavesASuccessorsColumn(t *testing.T) {
	s := newAbortStore(t)
	ctx := context.Background()
	s.abort()
	left := s.left("shared", abortOther)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The successor as Create writes it, and confirmed: the column holds
	// abortOther by right.
	for _, sql := range []string{
		`LOCK TABLE context_backends IN SHARE ROW EXCLUSIVE MODE`,
		`INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, finished_at) VALUES ('` + emcFromModel + `', '` + abortOther + `', 'x', 'done', now())`,
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if m := s.abortBeside(tx); m["unchecked_cleared"] != nil || m["warnings"] != nil || s.label(left) != abortOther {
		t.Errorf("the abort beside the successor: %v, label %q — want nothing cleared", m, s.label(left))
	}
}

// The answer and the log name what was cleared per model.
func TestAbortClearNamesTheModels(t *testing.T) {
	s := newAbortStore(t)
	s.left("shared", abortOther)
	s.left("shared", abortOther)
	s.left("shared", abortTenant)
	logs, prev := &i227LogBuf{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	m := s.abort()
	models, _ := m["unchecked_cleared_models"].(map[string]any)
	if m["unchecked_cleared"] != float64(3) || models[abortOther] != float64(2) || models[abortTenant] != float64(1) || len(models) != 2 {
		t.Errorf("abort: %v, want 3 cleared, by model", m)
	}
	var hit []string
	for _, l := range strings.Split(logs.take(), "\n") {
		if strings.Contains(l, "vectors of another model") {
			hit = append(hit, l)
		}
	}
	if !slices.ContainsFunc(hit, func(l string) bool {
		return strings.Contains(l, abortOther) && strings.Contains(l, abortTenant) && strings.Contains(l, s.id)
	}) {
		t.Errorf("log lines %q, want one that names the migration and both models", hit)
	}
}
