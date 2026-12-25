//go:build integration

// Issue #650, point 1: the space reference a migration is created with, and
// what a create takes over with the vectors an aborted migration left.
//
// Run: `go test -tags=integration ./internal/embedmigration/ -run Reference -count=1 -v`.
package embedmigration_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
)

// axisVec is the unit vector on axis i: two of one axis are one space, two of
// different ones are not.
func axisVec(i int) []float32 {
	v := make([]float32, 1024)
	v[i] = 1
	return v
}

// testReference answers the text of a space reference with axisVec(i).
func testReference(i int) func(context.Context, string) ([]float32, error) {
	return func(context.Context, string) ([]float32, error) { return axisVec(i), nil }
}

// referenceFixture is a store with an armed target for ref-model.
func referenceFixture(t *testing.T) (*pgxpool.Pool, embedmigration.CreateParams) {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	seedModel(t, pool, "ref-model", 1024)
	seedBackend(t, pool, "ref-backend", backends.LocalityLocal, backends.GlobalScope,
		map[string]backends.ModelSpec{"embed_next": {Model: "ref-model"}})
	return pool, embedmigration.CreateParams{FromModel: "qwen3-embedding-8b", ToModel: "ref-model", ToBackend: "ref-backend", Reference: testReference(1)}
}

func migrations(t *testing.T, pool *pgxpool.Pool) (n int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM context_embed_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCreateWritesTheSpaceReference(t *testing.T) {
	ctx := context.Background()
	pool, p := referenceFixture(t)

	refused := errors.New("the endpoint is down")
	down := p
	down.Reference = func(context.Context, string) ([]float32, error) { return nil, refused }
	if _, err := embedmigration.Create(ctx, pool, down, abundantDisk); !errors.Is(err, refused) {
		t.Errorf("create with a to_backend that does not embed the reference: %v, want its error", err)
	}
	unwired := p
	unwired.Reference = nil
	if _, err := embedmigration.Create(ctx, pool, unwired, abundantDisk); !errors.Is(err, embedmigration.ErrReferenceNotWired) {
		t.Errorf("create without a way to embed it: %v, want ErrReferenceNotWired", err)
	}
	if n := migrations(t, pool); n != 0 {
		t.Fatalf("migrations after the refused creates = %d, want 0", n)
	}

	id, err := embedmigration.Create(ctx, pool, p, abundantDisk)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := embedmigration.ReadReference(ctx, pool, id)
	if err != nil || ref.Text != embedmigration.ReferenceText || !slices.Equal(ref.Vec, axisVec(1)) {
		t.Fatalf("reference = %+v, %v; want the text of this release and to_backend's vector", ref, err)
	}

	// The arm counts what it stored as held to the reference; a release before
	// migration 211 does not know the count.
	if err := embedmigration.ApplyCycleDelta(ctx, pool, id, 5, 0, 0, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := embedmigration.ReadReference(ctx, pool, id); err != nil {
		t.Errorf("reference after a cycle of this release: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET migrated_count = migrated_count + 1, failed_count = failed_count + 0,
		skipped_count = skipped_count + 0, cursor_created_at = NULL WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := embedmigration.ReadReference(ctx, pool, id); !errors.Is(err, embedmigration.ErrVectorsBesideReference) {
		t.Errorf("reference after a cycle of a release before 211: %v, want ErrVectorsBesideReference", err)
	}
}

func TestCreateTakesOverTheReferenceOfTheVectorsItReuses(t *testing.T) {
	ctx := context.Background()
	pool, p := referenceFixture(t)
	first, err := embedmigration.Create(ctx, pool, p, abundantDisk)
	if err != nil {
		t.Fatal(err)
	}
	seedLeftoverNextBlock(t, pool, "reference-left", "ref-model")
	if err := embedmigration.Transition(ctx, pool, first, embedmigration.StatusPending, embedmigration.StatusAborted, embedmigration.WithAbortReason("test")); err != nil {
		t.Fatal(err)
	}
	set := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET `+sql+` WHERE id = $1::uuid`, first); err != nil {
			t.Fatal(err)
		}
	}
	p.ReuseExisting = true

	set(`migrated_count = 1`) // stored by a release before 211
	if _, err := embedmigration.Create(ctx, pool, p, abundantDisk); !errors.Is(err, embedmigration.ErrReuseUnreferenced) || !errors.Is(err, embedmigration.ErrVectorsBesideReference) {
		t.Errorf("reuse of vectors beside the reference: %v, want ErrReuseUnreferenced", err)
	}
	set(`migrated_count = 0, reference_vector = NULL, reference_text = NULL`)
	if _, err := embedmigration.Create(ctx, pool, p, abundantDisk); !errors.Is(err, embedmigration.ErrReuseUnreferenced) || !errors.Is(err, embedmigration.ErrNoReference) {
		t.Errorf("reuse of the vectors of a migration without a reference: %v, want ErrReuseUnreferenced", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET reference_text = 'the text of another release', reference_vector = $1`, pgvector.NewVector(axisVec(1))); err != nil {
		t.Fatal(err)
	}
	other := p
	other.Reference = testReference(2)
	if _, err := embedmigration.Create(ctx, pool, other, abundantDisk); !errors.Is(err, embedmigration.ErrReuseOtherSpace) {
		t.Errorf("reuse by a to_backend in another space: %v, want ErrReuseOtherSpace", err)
	}
	if n := migrations(t, pool); n != 1 {
		t.Fatalf("migrations after the refused creates = %d, want 1", n)
	}

	// The same space, a little off: the reference stays the one the vectors
	// were held to, text and vector.
	near := axisVec(1)
	near[2] = 0.05
	var asked string
	p.Reference = func(_ context.Context, text string) ([]float32, error) { asked = text; return near, nil }
	second, err := embedmigration.Create(ctx, pool, p, abundantDisk)
	if err != nil {
		t.Fatalf("reuse by a to_backend of the space: %v", err)
	}
	ref, err := embedmigration.ReadReference(ctx, pool, second)
	if err != nil || asked != "the text of another release" || ref.Text != asked || !slices.Equal(ref.Vec, axisVec(1)) {
		t.Errorf("reference of the migration that took the vectors over: asked %q, stored %+v (%v); want the aborted one's text and vector", asked, ref, err)
	}
}

// A create reads the leftover vectors before its probes and its scans. The
// migration that was active then stores its first vector and is aborted
// meanwhile: the insert would stand beside a vector nothing holds to the new
// reference.
func TestCreateRefusesAfterAMigrationEndedMeanwhile(t *testing.T) {
	ctx := context.Background()
	pool, p := referenceFixture(t)
	first, err := embedmigration.Create(ctx, pool, p, abundantDisk)
	if err != nil {
		t.Fatal(err)
	}
	meanwhile := p
	meanwhile.Reference = func(context.Context, string) ([]float32, error) {
		seedLeftoverNextBlock(t, pool, "reference-meanwhile", "ref-model")
		return axisVec(2), embedmigration.Transition(ctx, pool, first, embedmigration.StatusPending, embedmigration.StatusAborted, embedmigration.WithAbortReason("test"))
	}
	if _, err := embedmigration.Create(ctx, pool, meanwhile, abundantDisk); !errors.Is(err, embedmigration.ErrMigrationSinceChecks) {
		t.Fatalf("create: %v, want ErrMigrationSinceChecks", err)
	}
	if n := migrations(t, pool); n != 1 {
		t.Errorf("migrations = %d, want 1", n)
	}
	// The same when an older release counts a vector of the ended one.
	meanwhile.ReuseExisting = true
	meanwhile.Reference = func(context.Context, string) ([]float32, error) {
		_, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET migrated_count = migrated_count + 1`)
		return axisVec(1), err
	}
	if _, err := embedmigration.Create(ctx, pool, meanwhile, abundantDisk); !errors.Is(err, embedmigration.ErrMigrationSinceChecks) {
		t.Errorf("create while an older release counts at the last migration: %v, want ErrMigrationSinceChecks", err)
	}
	meanwhile.ReuseExisting = false
	if _, err := embedmigration.Create(ctx, pool, meanwhile, abundantDisk); !errors.Is(err, embedmigration.ErrRestEmbeddingNextData) {
		t.Errorf("create again: %v, want ErrRestEmbeddingNextData", err)
	}
}

// The abort of the active migration is written and not committed while the create
// reads the newest migration under its locks, and commits before the insert looks
// for an active one: the create must not go through beside the vectors the aborted
// migration left.
func TestCreateWaitsForAnAbortInFlight(t *testing.T) {
	ctx := context.Background()
	pool, p := referenceFixture(t)
	first, err := embedmigration.Create(ctx, pool, p, abundantDisk)
	if err != nil {
		t.Fatal(err)
	}
	abort, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = abort.Rollback(ctx) }()
	second := p
	second.Reference = testReference(2)
	second.UnderLock = func(ctx context.Context, _ pgx.Tx) error {
		seedLeftoverNextBlock(t, pool, "reference-in-flight", "ref-model") // the first one's, stored before its abort
		return embedmigration.Transition(ctx, abort, first, embedmigration.StatusPending, embedmigration.StatusAborted, embedmigration.WithAbortReason("test"))
	}
	done := make(chan struct{})
	var createErr error
	go func() {
		defer close(done)
		_, createErr = embedmigration.Create(ctx, pool, second, abundantDisk)
	}()
	testdb.WaitBlockedBy(t, pool, abort.Conn().PgConn().PID(), done, "the create", "")
	if err := abort.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if !errors.Is(createErr, embedmigration.ErrMigrationSinceChecks) {
		t.Errorf("create beside an abort in flight: %v, want ErrMigrationSinceChecks", createErr)
	}
	if n := migrations(t, pool); n != 1 {
		t.Errorf("migrations = %d, want 1", n)
	}
}

// The re-embed arm of a release before 211 goes on to the end of its cycle
// after an abort and counts at the aborted migration: a create beside such a
// ctxd would take its vectors for none.
func TestCreateRefusesBesideAnOlderArm(t *testing.T) {
	ctx := context.Background()
	pool, p := referenceFixture(t)
	connect := func(name, statement string) *pgx.Conn {
		t.Helper()
		cfg := pool.Config().ConnConfig.Copy()
		cfg.RuntimeParams["application_name"] = name
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close(ctx) })
		if statement != "" {
			if _, err := conn.Exec(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
		return conn
	}
	connect("ctxd CCCC4444 v211 env=", "")
	for _, c := range []struct{ session, statement, naming string }{
		{"ctxd AAAA2222 v210 env=", "", "ctxd AAAA2222 of schema 210"},
		{"", `listen "ctx_block_write"`, "a ctxd of an older release"},
	} {
		conn := connect(c.session, c.statement)
		if _, err := embedmigration.Create(ctx, pool, p, abundantDisk); !errors.Is(err, embedmigration.ErrOlderArm) || !strings.Contains(err.Error(), c.naming) {
			t.Errorf("create beside %q: %v, want ErrOlderArm naming %q", c.session, err, c.naming)
		}
		_ = conn.Close(ctx)
	}
	var gone bool
	for range 100 { // a closed session leaves pg_stat_activity a moment later
		if err := pool.QueryRow(ctx, `SELECT count(*) = 0 FROM pg_stat_activity WHERE application_name LIKE 'ctxd AAAA%' OR query LIKE 'listen "ctx%'`).Scan(&gone); err != nil || gone {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := embedmigration.Create(ctx, pool, p, abundantDisk); err != nil {
		t.Errorf("create beside a ctxd of this release alone: %v", err)
	}
}
