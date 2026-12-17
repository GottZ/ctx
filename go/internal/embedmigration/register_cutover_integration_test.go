//go:build integration

// Review round 1 of #644 (CodeRabbit T4): register's look at the stored
// vectors read whether embedding_old exists and then scanned the columns
// in a second statement. A confirm that committed between the two moved
// the model's vectors to embedding_old after the probe said there was no
// such column; the scan looked at the other two, found nothing, and a
// document prefix other than the built-in one went in over stored vectors
// of the model — which a rollback brings back into the serving column.
//
// Run: `go test -tags=integration ./internal/embedmigration/ -run TestCheckStoredVectorsHoldsAcrossACutover -count=1 -v`.
package embedmigration_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
)

// isVectorScan is the statement of the look that reads the vector columns.
func isVectorScan(sql string) bool {
	return strings.Contains(sql, "FROM context_blocks WHERE") && strings.Contains(sql, "embed_model = $1")
}

// cutoverRaceDB is the pool, with the confirm's column swap committed on
// another connection right before the look's scan — on the pool or inside
// a transaction the look opens.
type cutoverRaceDB struct {
	*pgxpool.Pool
	t       *testing.T
	fired   bool
	swapErr error
}

func (d *cutoverRaceDB) swap(ctx context.Context) {
	d.fired = true
	d.swapErr = pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		for _, sql := range []string{
			`SET LOCAL lock_timeout = '2s'`,
			`ALTER TABLE context_blocks RENAME COLUMN embedding TO embedding_old`,
			`ALTER TABLE context_blocks RENAME COLUMN embedding_next TO embedding`,
			`ALTER TABLE context_blocks RENAME COLUMN embed_model TO embed_model_old`,
			`ALTER TABLE context_blocks RENAME COLUMN embed_model_next TO embed_model`,
			`ALTER TABLE context_blocks ADD COLUMN embedding_next vector(1024), ADD COLUMN embed_model_next TEXT`,
		} {
			if _, err := tx.Exec(ctx, sql); err != nil {
				return err
			}
		}
		return nil
	})
	d.t.Logf("the swap beside the look: %v", d.swapErr)
}

func (d *cutoverRaceDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if !d.fired && isVectorScan(sql) {
		d.swap(ctx)
	}
	return d.Pool.QueryRow(ctx, sql, args...)
}

func (d *cutoverRaceDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := d.Pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &cutoverRaceTx{Tx: tx, d: d}, nil
}

type cutoverRaceTx struct {
	pgx.Tx
	d *cutoverRaceDB
}

func (x *cutoverRaceTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if !x.d.fired && isVectorScan(sql) {
		x.d.swap(ctx)
	}
	return x.Tx.QueryRow(ctx, sql, args...)
}

func TestCheckStoredVectorsHoldsAcrossACutover(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	// The serving column holds the old model's vectors (a model without a
	// register row), embedding_next the new one's: a migration ready to
	// confirm.
	vec := make([]float32, 1024)
	vec[0] = 1
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_blocks (category, title, content, scope, embedding, embed_model, embedding_next, embed_model_next)
		 VALUES ('learnings', 'served', 'a block', 'shared', $1, 'old-unregistered', $1, 'new-model')`, pgvector.NewVector(vec)); err != nil {
		t.Fatal(err)
	}
	prefix := "search_document: "
	db := &cutoverRaceDB{Pool: pool, t: t}
	err := embedmigration.CheckStoredVectors(ctx, db, embedmigration.ModelParams{
		ModelKey: "old-unregistered", Family: "test", NativeDims: 1024, StoredDims: 1024, DocumentPrefix: &prefix,
	})
	if !db.fired {
		t.Fatal("precondition: the swap did not run beside the look")
	}
	// The swap waited for the look's ACCESS SHARE lock until its own
	// lock_timeout: any other failure of the swap also leaves the vectors in
	// embedding, and the check below would pass without the lock (issue #650
	// point 13).
	var pgErr *pgconn.PgError
	if !errors.As(db.swapErr, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("swap error = %v, want lock_timeout (55P03) while the look holds ACCESS SHARE", db.swapErr)
	}
	if !errors.Is(err, embedmigration.ErrModelHasStoredVectors) {
		t.Fatalf("CheckStoredVectors = %v, want ErrModelHasStoredVectors: the model's vectors are stored (in embedding_old after the swap committed, in embedding if it waited)", err)
	}
}
