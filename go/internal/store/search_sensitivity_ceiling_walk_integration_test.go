//go:build integration

package store_test

// A browse under a sensitivity ceiling reads its page through a walk
// (store/blocks_list.go, ceilingWalk): under `credentials` one LATERAL arm
// per admitted scope on an index of migration 195, below it one arm per
// admitted scope and admitted level on an index of migration 206 (the one
// with the category for a browse with a category). The walk
// answers the rows of the statement before (searchBlocksSQL under the same
// ceiling) in its order.
//
//	go test -tags=integration ./internal/store/ -run TestCeilingWalkSameRowsAsTheFlatStatement -count=1 -v

import (
	"context"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestCeilingWalkSameRowsAsTheFlatStatement compares, page by page, the walk
// with the statement before over a raster of ceilings (the four levels),
// floors (none, one that takes a scope out below its level, one at
// `credentials`), read scopes (one, three, a scope without rows, a scope
// named twice, an empty list), a category, type exclusions, grants (which a
// ceiling does not answer in either form), limits, the probe row and cursors
// (every page of a full paging, without a category and with one, random
// rows of the listing, a tie, a position between rows), for the compact and the full browse — with the
// indexes and again after they are dropped. The fixture is the one of the
// walk of 195 (timestamps that tie in mass within a scope and across scopes,
// archived blocks), its blocks spread over the four levels.
func TestCeilingWalkSameRowsAsTheFlatStatement(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	f := listWalkSeed(t, pool)
	// The levels, spread by the id so every (scope, updated_at) tie holds
	// several; updated_at stays as written (no trigger writes it).
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET sensitivity_source = 'manual',
		sensitivity = (ARRAY['public','internal','personal','credentials'])[1 + abs(hashtext(id::text)) % 4]
		WHERE scope LIKE 'lw-%'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE context_blocks`); err != nil {
		t.Fatal(err)
	}
	var levels, tiedLevels int
	if err := pool.QueryRow(ctx, `SELECT count(DISTINCT sensitivity) FROM context_blocks WHERE scope = 'lw-a' AND NOT is_archived`).Scan(&levels); err != nil || levels != 4 {
		t.Fatalf("fixture: lw-a holds %d levels, want 4 (err %v)", levels, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM context_blocks
		WHERE NOT is_archived AND scope LIKE 'lw-%' GROUP BY scope, updated_at HAVING count(DISTINCT sensitivity) > 1) x`).Scan(&tiedLevels); err != nil || tiedLevels < 3 {
		t.Fatalf("fixture: %d (scope, updated_at) ties across levels, want at least 3 (err %v)", tiedLevels, err)
	}

	scopeSets := [][]string{
		{"lw-a"}, {"lw-b"}, {"lw-c"}, {"lw-none"},
		{"lw-a", "lw-b", "lw-c"}, {"lw-c", "lw-a"}, {"lw-a", "lw-a", "lw-b"}, {"lw-b", "lw-none"}, {},
	}
	ceilings := []backends.Sensitivity{backends.SensPublic, backends.SensInternal, backends.SensPersonal, backends.SensCredentials}
	floors := []map[string]backends.Sensitivity{
		nil,
		{"lw-b": backends.SensInternal},
		{"lw-a": backends.SensCredentials, "lw-c": backends.SensPersonal},
	}
	grantSets := [][]string{nil, f.grantsOutside, f.grantsInside}
	excludes := [][]string{nil, {"checkpoint"}, {"knowledge", "reference"}}
	categories := []string{"", "", "", "cat-1", "cat-none"}

	type kase struct {
		p     store.SearchBlocksParams
		walks bool // a walk is expected with every index standing
	}
	mk := func(scopes []string, max backends.Sensitivity, floor map[string]backends.Sensitivity, category string, grants, excl []string, limit int, probe, compact bool, after *store.SearchCursor) kase {
		return kase{
			p: store.SearchBlocksParams{ReadScopes: scopes, Category: category, Limit: limit, Compact: compact, After: after,
				GrantedBlockIDs: grants, TypesExclude: excl, ProbeNext: probe,
				Sensitivity: &store.SearchSensitivityCeiling{Max: max, Floor: floor}},
			// Every browse under a ceiling walks: below credentials on the
			// index of 206 its category, or none, names.
			walks: true,
		}
	}
	pages, walked := 0, 0
	check := func(t *testing.T, c kase) []string {
		t.Helper()
		base, ba, baseCustom := store.SearchStatementForIndexesTest(c.p, false, false, false, false)
		walk, wa, walkCustom := store.SearchStatementForIndexesTest(c.p, true, true, true, true)
		if !baseCustom || strings.Contains(base, "CROSS JOIN LATERAL") {
			t.Fatalf("%+v: without the indexes the statement is a walk, or not sent for a custom plan (%v)", c.p, baseCustom)
		}
		if c.walks != (walk != base) || c.walks == walkCustom {
			t.Fatalf("%+v: walk expected %v, statement differs %v, custom plan %v", c.p, c.walks, walk != base, walkCustom)
		}
		want := listRows(t, pool, base, ba)
		pages++
		if !c.walks {
			return want
		}
		walked++
		if got := listRows(t, pool, walk, wa); !slices.Equal(got, want) {
			s := c.p.Sensitivity
			t.Errorf("ceiling %s floor %v scopes %v category %q grants %d excl %v limit %d probe %v compact %v after %+v:\n walk   %d rows %v\n before %d rows %v",
				s.Max, s.Floor, c.p.ReadScopes, c.p.Category, len(c.p.GrantedBlockIDs), c.p.TypesExclude, c.p.Limit, c.p.ProbeNext, c.p.Compact, c.p.After,
				len(got), got, len(want), want)
		}
		return want
	}

	run := func(t *testing.T) {
		pages, walked = 0, 0
		rng := rand.New(rand.NewPCG(744, 2))
		// Full pagings: every page of every listing at a small page size,
		// the cursor taken from the page as a client takes it.
		for _, category := range []string{"", "cat-1"} {
			for _, scopes := range scopeSets {
				for _, max := range ceilings {
					for fi, floor := range floors {
						compact := (fi+len(scopes))%2 == 0
						keys := listKeys(t, pool, scopes, []string{})
						var after *store.SearchCursor
						for page := 0; page <= len(keys)/7+1; page++ {
							rows := check(t, mk(scopes, max, floor, category, nil, nil, 7, true, compact, after))
							if len(rows) < 8 {
								break
							}
							// The seventh row of the page, read back by its
							// position in the admitted listing.
							var k store.SearchCursor
							c := store.SearchSensitivityCeiling{Max: max, Floor: floor}
							lv, sc := store.CeilingBindsForTest(c, scopes)
							if err := pool.QueryRow(ctx, `SELECT updated_at, id::text FROM context_blocks
							WHERE NOT is_archived AND scope = ANY($1::text[]) AND sensitivity = ANY($2::text[])
							  AND ($4 = '' OR category = $4)
							ORDER BY updated_at DESC, id DESC OFFSET $3 LIMIT 1`, sc, lv, (page+1)*7-1, category).Scan(&k.UpdatedAt, &k.ID); err != nil {
								t.Fatalf("cursor of page %d: %v", page, err)
							}
							after = &k
						}
					}
				}
			}
		}
		// Random pages.
		for range 500 {
			scopes := scopeSets[rng.IntN(len(scopeSets))]
			c := mk(scopes, ceilings[rng.IntN(len(ceilings))], floors[rng.IntN(len(floors))], categories[rng.IntN(len(categories))],
				grantSets[rng.IntN(len(grantSets))], excludes[rng.IntN(len(excludes))], []int{1, 2, 3, 10, 50}[rng.IntN(5)],
				rng.IntN(2) == 0, rng.IntN(2) == 0, nil)
			keys := listKeys(t, pool, scopes, []string{})
			switch n := rng.IntN(4); {
			case n == 1 && len(keys) > 0:
				k := keys[rng.IntN(len(keys))]
				c.p.After = &k
			case n == 2 && len(keys) > 0:
				// A position between rows: the timestamp of a row, an id no
				// row has.
				k := keys[rng.IntN(len(keys))]
				c.p.After = &store.SearchCursor{UpdatedAt: k.UpdatedAt, ID: "7fffffff-ffff-7fff-bfff-ffffffffffff"}
			case n == 3:
				c.p.After = &store.SearchCursor{UpdatedAt: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), ID: "00000000-0000-0000-0000-000000000000"}
			}
			check(t, c)
		}
		// The count is not a fixed number: the levels follow the hash of
		// random ids.
		t.Logf("%d pages compared, %d of them on a walk", pages, walked)
		if walked < 400 || walked != pages {
			t.Errorf("%d of %d pages compared on a walk, want every page and at least 400", walked, pages)
		}
	}
	t.Run("with_index", run)
	for _, ix := range []string{"idx_blocks_scope_updated", "idx_blocks_scope_category_updated", "idx_blocks_scope_sensitivity_updated", "idx_blocks_scope_category_sensitivity_updated"} {
		if _, err := pool.Exec(ctx, `DROP INDEX `+ix); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("without_index", run)
}
