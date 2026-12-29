//go:build integration

package handler

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestQueryTemporalRankingKeepsTheDayAsked: a question about a day, with or
// without a part of it, puts the blocks of that day before those of its
// neighbours, whatever time of day their content names (issue #487). Written
// and ranked as TestQueryTemporalRanking does: content_times from the
// production extraction, the order the stage is handed flat, then the query's
// Step 6a on the rules' answer. Before, an hour on a day ahead moved the
// gravity onto the next day, and a day behind left out every block of it that
// named a time.
func TestQueryTemporalRankingKeepsTheDayAsked(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC) // a Sunday

	dayOf := map[string]string{}
	textOf := map[string]string{}
	var ids []string
	for d := 18; d <= 26; d++ {
		for _, at := range []string{"", " 07:00", " 21:00"} {
			day := fmt.Sprintf("2026-11-%02d", d)
			content := "Eintrag am " + day + at + "."
			b, err := store.UpsertBlock(ctx, pool, "learnings", "rank487 "+day+at, content,
				nil, nil, "private", true, store.SensitivityWrite{}, "knowledge")
			if err != nil {
				t.Fatalf("seed %s: %v", content, err)
			}
			if _, err := store.RefreshTemporal(ctx, pool, b.ID, b.Content, time.Time{}); err != nil {
				t.Fatalf("seed %s: temporal rows: %v", content, err)
			}
			dayOf[b.ID], textOf[b.ID] = day, day+at
			ids = append(ids, b.ID)
		}
	}
	flat := make([]rrf.SearchResult, len(ids))
	for rank, i := range rand.New(rand.NewPCG(487, 7)).Perm(len(ids)) {
		flat[rank] = rrf.SearchResult{ID: ids[i], RRFScore: 1}
	}

	for _, q := range []struct{ query, day string }{
		{"Was steht am Dienstag früh an?", "2026-11-24"},
		{"What is planned for Tuesday evening?", "2026-11-24"},
		{"Was steht morgen Abend an?", "2026-11-23"},
		{"Was steht morgen an?", "2026-11-23"},
		{"Was ist heute Abend?", "2026-11-22"},
		{"Was ist heute passiert?", "2026-11-22"},
		{"Was war gestern?", "2026-11-21"},
		{"Was ist gestern Abend schiefgegangen?", "2026-11-21"},
		{"What broke on Thursday night?", "2026-11-19"},
	} {
		ranked, rules, weights := rankTemporal(ctx, pool, q.query, now, flat)
		var first []string
		for _, r := range ranked[:3] {
			first = append(first, textOf[r.ID])
		}
		if slices.ContainsFunc(ranked[:3], func(r rrf.SearchResult) bool { return dayOf[r.ID] != q.day }) {
			t.Errorf("%q (rules %s, weights %s): first three %q, want the three blocks of %s", q.query, rules, weights, first, q.day)
		}
	}
}
