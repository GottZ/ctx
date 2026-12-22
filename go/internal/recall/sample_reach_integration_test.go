//go:build integration

package recall_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/recall"
	"github.com/GottZ/ctx/internal/testdb"
)

// readRows counts the rows the client read from context_access_log.
type readRows struct{ n atomic.Int64 }

type accessLogRead struct{}

func (r *readRows) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, accessLogRead{}, strings.Contains(d.SQL, "context_access_log") || strings.Contains(d.SQL, "recall_log"))
}

func (r *readRows) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	if ours, _ := ctx.Value(accessLogRead{}).(bool); ours {
		r.n.Add(d.CommandTag.RowsAffected())
	}
}

// TestSampleLogQueriesReadsWhatItTakes: the log sample stops after the
// queries it needs and reads no more of the log than a batch behind them. It
// left a stream over the whole window, and closing that still read the rest
// of it over the wire: at a row per result block and 30 days, millions.
func TestSampleLogQueriesReadsWhatItTakes(t *testing.T) {
	db := testdb.SetupTestDB(t)
	ctx := context.Background()
	const logged = 20_000
	if _, err := db.Exec(ctx, `INSERT INTO context_access_log (action, query_text, created_at)
	  SELECT 'query', 'question ' || (g % 5000), now() - make_interval(secs => g) FROM generate_series(1, $1) g`, logged); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 10; i++ {
		seedCacheEntry(t, db, fmt.Sprintf("question %d", i), int64(i))
	}
	cfg, err := pgxpool.ParseConfig(db.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	read := &readRows{}
	cfg.ConnConfig.Tracer = read
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	vecs, _, err := recall.SampleLogQueries(ctx, pool, sampleModel, embed.PrefixQuery.Builtin(), 5)
	if err != nil || len(vecs) != 5 {
		t.Fatalf("%d vectors, %v", len(vecs), err)
	}
	if n := read.n.Load(); n == 0 || n > 1000 {
		t.Errorf("the sample of 5 read %d of %d log rows", n, logged)
	}
	// None cached: it gives up after its distinct texts, not at the window's end.
	read.n.Store(0)
	if vecs, _, err := recall.SampleLogQueries(ctx, pool, "another model", embed.PrefixQuery.Builtin(), 5); err != nil || len(vecs) != 0 {
		t.Fatalf("%d vectors, %v", len(vecs), err)
	}
	if n := read.n.Load(); n == 0 || n > 1000 {
		t.Errorf("a sample without a cached query read %d of %d log rows", n, logged)
	}
}

// TestSampleLOOReachesClusteredRows: ids lie in clusters after a bulk
// import, and the interpolated boundaries then name fewer rows than asked
// for. The sample fills up from between the picks and finds every row of the
// window; it only walked on from the last pick, and found 4 of 10.
func TestSampleLOOReachesClusteredRows(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	// Nine ids within a millisecond, the tenth a day later: every boundary
	// but the first falls into the gap.
	for i := range 10 {
		id := fmt.Sprintf("019f0000-0000-7000-8000-%012d", i)
		if i == 9 {
			id = "019f0526-5c00-7000-8000-000000000009"
		}
		if _, err := pool.Exec(ctx, `INSERT INTO context_blocks (id, category, title, content, scope, embedding)
		  VALUES ($1::uuid, 'learnings', $2, 'c', 'loo-clustered', $3)`, id, fmt.Sprintf("clustered %d", i), pgvec.NewVector(seededVec(int64(900+i)))); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []int{5, 10, 25} {
		got, err := recall.SampleLOO(ctx, pool, []string{"loo-clustered"}, []string{"knowledge"}, n)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, s := range got {
			seen[s.ID] = true
		}
		if want := min(n, 10); len(got) != want || len(seen) != want {
			t.Errorf("asked for %d: %d rows, %d of them distinct, want %d", n, len(got), len(seen), want)
		}
		again, err := recall.SampleLOO(ctx, pool, []string{"loo-clustered"}, []string{"knowledge"}, n)
		if err != nil {
			t.Fatal(err)
		}
		for i := range got {
			if i >= len(again) || got[i].ID != again[i].ID {
				t.Fatalf("asked for %d: another sample on the second run", n)
			}
		}
	}
}
