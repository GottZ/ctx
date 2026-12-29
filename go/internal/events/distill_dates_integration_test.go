//go:build integration

package events

import (
	"context"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestDistillBlockKeepsTheDatesOfItsText (#451): the block of a session
// holds the dates of its text after every run that writes it. RED before: its
// date rows came with the next start of ctxd and stayed those of that text.
func TestDistillBlockKeepsTheDatesOfItsText(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	stub := a8NewStub(t, a9Stub)
	s := a8Scheduler(pool, a8Config(), a9Source(1, 1, 0), a8Pool(stub.srv.URL))
	st := newDistillBlockState(dfRoot, a9Man1, 0)
	st.newest = a9ManifestN(1)
	opts := distillWriteOpts{category: "session-insights", scope: dfScope, typeName: "insight",
		sensitivity: backends.SensInternal, maxRunes: 6000, sourceLabel: dfLabel}
	for _, claim := range []string{"Der Umzug ist für 2031-02-03 geplant.", "Der Umzug wurde auf 2032-05-04 verschoben."} {
		st.addBatch(distillExtractResult{insights: []distillKept{{claim: claim,
			quote: strings.Repeat("harmloser Zitattext aus dem Transkript. ", 2), blockID: a8Block1, chunk: 1}}}, distillLedger{}, 10, nil)
		if err := s.distillWriteBlock(ctx, opts, st); err != nil {
			t.Fatalf("write: %v", err)
		}
		var id, content string
		if err := pool.QueryRow(ctx, `SELECT id::text, content FROM context_blocks WHERE category = 'session-insights'`).Scan(&id, &content); err != nil {
			t.Fatal(err)
		}
		var days []string
		for _, at := range store.ExtractDates(content) {
			days = append(days, at.UTC().Format("2006-01-02"))
		}
		if !strings.Contains(strings.Join(days, " "), claim[strings.Index(claim, "20"):][:10]) {
			t.Fatalf("fixture: the block's text yields %q, not the date of %q", days, claim)
		}
		testdb.WantBlockDates(t, pool, id, claim, days)
	}
}
