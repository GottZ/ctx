//go:build integration

package rows_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive/rows"
	"github.com/GottZ/ctx/internal/testdb"
)

// pageCounter counts the statements that read a page.
type pageCounter struct{ n int }

func (c *pageCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.Contains(q.SQL, "t.request_z") {
		c.n++
	}
	return ctx
}
func (*pageCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestPlanReadPages: a page ends at its number of rows or at 16 MiB of
// compressed rows, whichever comes first; a larger row is a page of its own;
// and whatever ends one, every row is read once, in the order of the plan.
func TestPlanReadPages(t *testing.T) {
	_, dsn := testdb.SetupTestDBWithDSN(t)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pages := &pageCounter{}
	cfg.ConnConfig.Tracer = pages
	ctx := context.Background()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	const mib = 1 << 20
	for _, c := range []struct {
		name   string
		stored []int
		page   int
		want   int
	}{
		{"by rows", make([]int, 25), 10, 3},
		{"the last page is full", make([]int, 20), 10, 2},
		{"by bytes", []int{9 * mib, 9 * mib, 9 * mib, 7 * mib, 0, mib}, 10, 4}, // 9, 9, 9+7+0, 1
		{"a row larger than a page", []int{0, 20 * mib, 0, 20 * mib, 20 * mib}, 10, 5},
	} {
		if _, err := pool.Exec(ctx, `DELETE FROM context_call_archive`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes, stored_bytes)
		  SELECT '2026-12-10'::timestamptz + n * interval '1 minute', 'pp', '{private}', s FROM unnest($1::int[]) WITH ORDINALITY u(s, n)`, c.stored); err != nil {
			t.Fatal(err)
		}
		plan, err := rows.List(ctx, pool, "true", nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		pages.n = 0
		var got []string
		if err := plan.Read(ctx, pool, "true", nil, c.page, func(r *rows.Raw) error {
			got = append(got, r.ID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var want []string
		for id := range plan.IDs() {
			want = append(want, uuid.UUID(id).String())
		}
		if len(want) != len(c.stored) || !slices.Equal(got, want) {
			t.Errorf("%s: read %q, planned %q", c.name, got, want)
		}
		if pages.n != c.want {
			t.Errorf("%s: %d pages, want %d", c.name, pages.n, c.want)
		}
	}
}
