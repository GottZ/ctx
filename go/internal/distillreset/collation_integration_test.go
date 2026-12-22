//go:build integration

package distillreset

import (
	"context"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

// TestReportOrderIsTheBytesOnEveryCluster (#525): the dry run and the
// run that writes list the same rows in the same order, the bytes of their
// titles, whatever collation the database has. Before, the dry run and the
// skipped rows sorted in the database's collation, the write in bytes (Go),
// and on a cluster with a glibc locale the sort of long titles outside its
// tables (emoji, CJK extensions) took seconds to minutes.
func TestReportOrderIsTheBytesOnEveryCluster(t *testing.T) {
	pool := testdb.SetupTestDBLinguistic(t)
	ctx := context.Background()
	drSeedTypes(t, pool)
	for _, title := range []string{"alpha", "Zeta", "beta", "Ärger", "10", "9"} {
		drBlock(t, pool, title, drShadow)
	}
	for _, title := range []string{"derived alpha", "derived Zeta"} {
		if _, err := pool.Exec(ctx,
			`UPDATE context_blocks SET metadata = metadata || '{"provenance":{"v":1,"arm":"other"}}'::jsonb WHERE id = $1::uuid`,
			drBlock(t, pool, title, drShadow)); err != nil {
			t.Fatalf("derive %q: %v", title, err)
		}
	}
	titles := func(rows []Row) (out []string) {
		for _, r := range rows {
			out = append(out, r.Title)
		}
		return out
	}
	want := []string{"10", "9", "Zeta", "alpha", "beta", "Ärger"}
	wantSkipped := []string{"derived Zeta", "derived alpha"}
	for _, apply := range []bool{false, true} {
		res, err := Run(ctx, pool, drIdentity(), Options{FromType: drShadow, Apply: apply})
		if err != nil {
			t.Fatalf("Run(apply=%v): %v", apply, err)
		}
		if got := titles(res.Rows); !slices.Equal(got, want) {
			t.Errorf("apply=%v lists %q, want the byte order %q", apply, got, want)
		}
		if got := titles(res.Skipped); !slices.Equal(got, wantSkipped) {
			t.Errorf("apply=%v skips %q, want the byte order %q", apply, got, wantSkipped)
		}
	}
}
