//go:build integration

// query.ef_search (issue #694): the depth of the semantic arm is set for the
// transaction of the ctx_rrf statement, and for nothing else.
//
//	go test -tags=integration ./internal/rrf/ -run TestEfSearch -count=1 -v
package rrf_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/testdb"
)

const efGUC = "hnsw.ef_search"

// efDatabaseDepth is the depth the test database carries, set the way an
// operator sets it; neither pgvector's 40 nor a depth a test asks for.
const efDatabaseDepth = "77"

func efSetup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	if _, err := pool.Exec(context.Background(),
		`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET hnsw.ef_search = `+efDatabaseDepth+`', current_database()); END $$`); err != nil {
		t.Fatalf("alter database: %v", err)
	}
	return pool
}

func efIsSearch(sql string) bool {
	return strings.Contains(sql, "FROM ctx_rrf(") || strings.Contains(sql, "FROM ctx_rrf_arms(")
}

func efSearch(ctx context.Context, pool *pgxpool.Pool, scope string, policy rrf.SelectorPolicy) ([]rrf.SearchResult, rrf.SelectorDecision, error) {
	return rrf.Search(ctx, pool, w021Query(), "zzqqxx", "zzqqxx", []string{scope}, nil, nil, 50, "", "",
		testVisibleTypes, nil, nil, nil, nil, nil, policy)
}

// TestEfSearchReachesTheStatementOnly: a set depth holds in the transaction of
// the search and is gone from the session after it; without one the search runs
// at the database's value, as it did before the key existed.
func TestEfSearchReachesTheStatementOnly(t *testing.T) {
	pool := efSetup(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	w021Insert(t, pool, "019f9694-0000-7000-9000-000000000001", "ef694", "knowledge", false, w021Embedding(1), now)

	for _, tc := range []struct {
		name  string
		depth int
		want  string
	}{
		{"not set, on a fresh connection", 0, efDatabaseDepth},
		{"set, on a fresh connection", 123, "123"},
		{"pgvector's smallest", 1, "1"},
		{"pgvector's largest", guard.EfSearchMax, strconv.Itoa(guard.EfSearchMax)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			watched, w := testdb.WatchSetting(t, pool, 1, efGUC, efIsSearch)
			for range 2 { // the second one runs on the session the first left
				res, _, err := efSearch(ctx, watched, "ef694", rrf.SelectorPolicy{EfSearch: tc.depth})
				if err != nil {
					t.Fatalf("search: %v", err)
				}
				if len(res) != 1 {
					t.Fatalf("%d results, want 1", len(res))
				}
				if got := w.Take(); !slices.Equal(got, []string{tc.want}) {
					t.Errorf("%s at the search = %v, want [%s]", efGUC, got, tc.want)
				}
			}
			var after string
			var pid uint32
			if err := watched.QueryRow(ctx, `SELECT current_setting($1), pg_backend_pid()`, efGUC).Scan(&after, &pid); err != nil {
				t.Fatal(err)
			}
			if after != efDatabaseDepth {
				t.Errorf("%s on the session after the search = %s, want the database's %s", efGUC, after, efDatabaseDepth)
			}
			for _, p := range w.PIDs() {
				if p != pid {
					t.Errorf("a search ran on session %d, the read after it on %d: the read proves nothing", p, pid)
				}
			}
		})
	}
}

// TestEfSearchInACallersTransaction is the measurement seam: SearchTx sets the
// depth in the transaction it was handed, and ctx_rrf_arms after it runs at the
// same one.
func TestEfSearchInACallersTransaction(t *testing.T) {
	pool := efSetup(t)
	ctx := context.Background()
	w021Insert(t, pool, "019f9694-0000-7000-9000-000000000002", "ef694", "knowledge", false, w021Embedding(1), time.Now())
	watched, w := testdb.WatchSetting(t, pool, 1, efGUC, efIsSearch)
	policy := rrf.SelectorPolicy{EfSearch: 123}
	err := pgxdb.Read(ctx, watched, pgxdb.At("test"), func(tx pgx.Tx) error {
		_, dec, err := rrf.SearchTx(ctx, watched, tx, w021Query(), "zzqqxx", "zzqqxx", []string{"ef694"}, nil, nil, 50, "", "",
			testVisibleTypes, nil, nil, nil, nil, nil, policy)
		if err != nil {
			return err
		}
		_, err = rrf.ArmRanksTx(ctx, tx, dec, policy, w021Query(), "zzqqxx", "zzqqxx", []string{"ef694"}, nil, nil, 50, "", "",
			testVisibleTypes, nil, nil, nil, nil, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Take(); !slices.Equal(got, []string{"123", "123"}) {
		t.Errorf("%s at the fusion and the arms = %v, want [123 123]", efGUC, got)
	}
}

// TestEfSearchWithTheSelector: the exact arm reads no index and runs without
// the depth, and the ann retry after an exact_cap_hit runs with it. The retry
// needs a transaction of its own: the cap guard's error aborts the one it was
// raised in.
func TestEfSearchWithTheSelector(t *testing.T) {
	pool := efSetup(t)
	ctx := context.Background()
	w024Bulk(t, pool, "ef694", 10, true)
	watched, w := testdb.WatchSetting(t, pool, 1, efGUC, efIsSearch)
	policy := rrf.SelectorPolicy{Enabled: true, ExactMax: 64, GreyMax: 65536, GreyScanTuples: 60000, StatsTTL: time.Minute, EfSearch: 123}

	_, dec, err := efSearch(ctx, watched, "ef694", policy)
	if err != nil {
		t.Fatal(err)
	}
	if dec.Mode != rrf.ModeExact {
		t.Fatalf("decision %+v, want exact", dec)
	}
	if got := w.Take(); !slices.Equal(got, []string{efDatabaseDepth}) {
		t.Errorf("%s at the exact search = %v, want the database's [%s]", efGUC, got, efDatabaseDepth)
	}

	// The scope grows past the cap between the probe and the statement.
	w.BeforeNext(func() {
		if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope, embedding, type_name)
			SELECT 'knowledge', 'late-' || g, 'late', 'ef694', $1::vector, 'knowledge' FROM generate_series(1, 80) g`,
			pgvec.NewVector(w021Query())); err != nil {
			t.Errorf("the late rows: %v", err)
		}
	})
	res, dec, err := efSearch(ctx, watched, "ef694", policy)
	if err != nil {
		t.Fatalf("the retry after the cap hit: %v", err)
	}
	if dec.Mode != rrf.ModeANN || dec.Reason != rrf.ReasonExactCapHit {
		t.Fatalf("decision %+v, want ann after exact_cap_hit", dec)
	}
	if len(res) != 50 {
		t.Errorf("%d results, want 50", len(res))
	}
	if got := w.Take(); !slices.Equal(got, []string{efDatabaseDepth, "123"}) {
		t.Errorf("%s at the exact attempt and the ann retry = %v, want [%s 123]", efGUC, got, efDatabaseDepth)
	}
}

// TestEfSearchInTheGreyZone: grey is the ann arm with a scan budget and runs at
// the depth too.
func TestEfSearchInTheGreyZone(t *testing.T) {
	pool := efSetup(t)
	ctx := context.Background()
	w024Bulk(t, pool, "ef694", 70, true)
	w024Bulk(t, pool, "ef694big", 300, true)
	w024Analyze(t, pool)
	watched, w := testdb.WatchSetting(t, pool, 1, efGUC, efIsSearch)
	policy := w024Policy()
	policy.EfSearch = 123
	_, dec, err := efSearch(ctx, watched, "ef694", policy)
	if err != nil {
		t.Fatal(err)
	}
	if dec.Mode != rrf.ModeGrey {
		t.Fatalf("decision %+v, want grey", dec)
	}
	if got := w.Take(); !slices.Equal(got, []string{"123"}) {
		t.Errorf("%s at the grey search = %v, want [123]", efGUC, got)
	}
}

// TestEfSearchRangeIsPgvectors reads the range of hnsw.ef_search from the
// server: config's V80 takes 1 to guard.EfSearchMax without asking it.
func TestEfSearchRangeIsPgvectors(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	var lo, hi string
	if err := pgxdb.Probe(ctx, pool, "", func(tx pgx.Tx) error {
		// A fresh backend knows the setting once the library is loaded.
		if _, err := tx.Exec(ctx, `SELECT ('[0]'::vector)::text`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT min_val, max_val FROM pg_settings WHERE name = $1`, efGUC).Scan(&lo, &hi)
	}); err != nil {
		t.Fatal(err)
	}
	if lo != "1" || hi != strconv.Itoa(guard.EfSearchMax) {
		t.Errorf("pgvector takes %s to %s, V80 takes 1 to %d", lo, hi, guard.EfSearchMax)
	}
	// And one past it fails the search, which is why V80 is fatal.
	_, _, err := efSearch(ctx, pool, "ef694", rrf.SelectorPolicy{EfSearch: guard.EfSearchMax + 1})
	if err == nil || !strings.Contains(err.Error(), "outside the valid range") {
		t.Errorf("a search at %d: %v, want pgvector's range error", guard.EfSearchMax+1, err)
	}
}
