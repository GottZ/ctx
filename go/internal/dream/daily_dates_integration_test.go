//go:build integration

package dream

import (
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestDailyReportKeepsTheDatesOfItsText (#451): the daily report holds
// the dates of its text from its write on, and those of the new text when the
// day is written again. RED before: its date rows came with the next start of
// ctxd and stayed those of the first text.
func TestDailyReportKeepsTheDatesOfItsText(t *testing.T) {
	ctx, pool, _, _ := aplSetup(t)
	w := aplBackend(t, aplCompletion("Umzug geplant für 2031-02-03.", "stop"), aplCompletion("Umzug verschoben auf 2032-05-04.", "stop"))
	r := aplRouter(t, ctx, pool, w.srv.URL)
	aplBlock(t, ctx, pool, r, aplScopeA1, "Router-Umbau", "Inhalt.", backends.SensInternal)
	for _, day := range []string{"2031-02-03", "2032-05-04"} {
		if _, err := GenerateDailyReport(ctx, pool, r, aplScopeA1); err != nil {
			t.Fatalf("GenerateDailyReport: %v", err)
		}
		var id string
		if err := pool.QueryRow(ctx, `SELECT id::text FROM context_blocks WHERE scope = $1 AND lifecycle_state = 'synthesis'`, aplScopeA1).Scan(&id); err != nil {
			t.Fatal(err)
		}
		testdb.WantBlockDates(t, pool, id, "the report about "+day, []string{day})
	}
}
