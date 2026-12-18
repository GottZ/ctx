//go:build integration

package dream

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/store"
)

//	go test -tags=integration -p 1 ./internal/dream/ -run TestArchivePipelineDailySynthesisScopeGivenAway -count=1 -v

// afterQuery is a pgx tracer that runs do once, when the first query whose
// text contains match has ended.
type afterQuery struct {
	match string
	once  sync.Once
	do    func()
}

func (a *afterQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, a.match) {
		return context.WithValue(ctx, a, true)
	}
	return ctx
}

func (a *afterQuery) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(a) != nil {
		a.once.Do(a.do)
	}
}

// TestArchivePipelineDailySynthesisScopeGivenAwayWhileTheReportReads (#716
// round 2, P2; the bot's TOCTOU at synthesize_report.go): the daily report
// reads its scope's activity, tenant A's (a dream link of the day, no new
// block), then A is deleted and the scope's name is given to tenant B before
// the report's last reads. The prompt shows A's counts and no block, so no
// block ties the row to A. The report's owner is the scope's tenant at
// the start of its reads (A), the writer finds the scope B's and writes no
// row; it never lands under B, both tenants listed.
func TestArchivePipelineDailySynthesisScopeGivenAwayWhileTheReportReads(t *testing.T) {
	ctx, pool, a, b := aplSetup(t)
	w := aplBackend(t, aplCompletion("Zwei Entscheidungen.", "stop"))
	r := aplRouter(t, ctx, pool, w.srv.URL)
	// A's day: a dream link between two blocks archived the same day — the
	// prompt shows counts and no block (as in "a day without a new block").
	src := aplBlock(t, ctx, pool, r, aplScopeA1, "Notiz Router", "Inhalt.", backends.SensInternal)
	dst := aplBlock(t, ctx, pool, r, aplScopeA1, "Notiz Embedding", "Inhalt.", backends.SensInternal)
	if n, err := WriteLinks(ctx, pool, blocktype.NewRegistry().Snapshot(), src.ID, aplScopeA1, 1,
		[]Link{{TargetID: dst.ID, Relationship: "topical", Confidence: 0.9}}); err != nil || n != 1 {
		t.Fatalf("WriteLinks: %d, %v", n, err)
	}
	for _, id := range []string{src.ID, dst.ID} {
		if _, err := store.DeleteBlock(ctx, pool, id, []string{aplScopeA1}); err != nil {
			t.Fatal(err)
		}
	}
	pol := aplPolicy(a, "dream-daily-synthesis")
	pol.Tenants[b] = true
	rec := archiveTestRecorder(t, pol, record.Options{Pool: pool, Version: "test"})

	cfg := pool.Config()
	hook := &afterQuery{match: "FROM context_dream_links", do: func() {
		if err := store.PruneTenant(ctx, pool, a, store.AuditStamp{}); err != nil {
			t.Errorf("PruneTenant: %v", err)
			return
		}
		if _, err := store.AssignTenantScope(ctx, pool, b, aplScopeA1, nil); err != nil {
			t.Errorf("the scope's name to B: %v", err)
		}
	}}
	cfg.ConnConfig.Tracer = hook
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()

	// The report's own write after the call may fail on the scope's new
	// owner; the archive is what this test reads.
	_, _ = GenerateDailyReport(ctx, traced, r, aplScopeA1)
	aplSettle(t, ctx, pool, rec)
	sent, _ := w.calls()
	if len(sent) != 1 {
		t.Fatalf("the backend got %d calls, want 1 (the hook ran: %v)", len(sent), hookRan(hook))
	}
	if _, usr := aplMessages(t, sent[0]); strings.Contains(usr, "Neue Blocks") || !strings.Contains(usr, "topical") {
		t.Fatalf("premise: the prompt shows A's counts and no block: %q", usr)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_call_archive`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d archive row(s) with tenant A's report written under tenant B, which holds the scope's name now", n)
	}
	if s := rec.Stats(); s.SkippedTenant != 1 || s.Recorded != 0 {
		t.Errorf("recorder stats %+v, want the call skipped for its tenant", s)
	}
}

// hookRan reports whether the tracer's action ran.
func hookRan(a *afterQuery) bool {
	ran := true
	a.once.Do(func() { ran = false })
	return ran
}

// TestArchivePipelineDailySynthesisArchiveSwitchedOnWhileTheReportReads (#716
// round 2, independent review F4): archive.record is hot. It is switched on
// while the report reads its scope's data; the call goes out after it, so its
// row is written, and on a day without a new block only the owner anchors
// it. The owner is read whether the archive records or not.
func TestArchivePipelineDailySynthesisArchiveSwitchedOnWhileTheReportReads(t *testing.T) {
	ctx, pool, a, _ := aplSetup(t)
	w := aplBackend(t, aplCompletion("Ein Link.", "stop"))
	r := aplRouter(t, ctx, pool, w.srv.URL)
	src := aplBlock(t, ctx, pool, r, aplScopeA1, "Notiz Router", "Inhalt.", backends.SensInternal)
	dst := aplBlock(t, ctx, pool, r, aplScopeA1, "Notiz Embedding", "Inhalt.", backends.SensInternal)
	if n, err := WriteLinks(ctx, pool, blocktype.NewRegistry().Snapshot(), src.ID, aplScopeA1, 1,
		[]Link{{TargetID: dst.ID, Relationship: "topical", Confidence: 0.9}}); err != nil || n != 1 {
		t.Fatalf("WriteLinks: %d, %v", n, err)
	}
	for _, id := range []string{src.ID, dst.ID} {
		if _, err := store.DeleteBlock(ctx, pool, id, []string{aplScopeA1}); err != nil {
			t.Fatal(err)
		}
	}
	var on atomic.Bool
	pol := aplPolicy(a, "dream-daily-synthesis")
	rec := record.New(record.Options{Pool: pool, Version: "test", Policy: func() record.Policy {
		p := pol
		p.Record = on.Load()
		return p
	}})
	record.Install(rec)
	callarchive.SetEnabled(on.Load)
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})

	cfg := pool.Config()
	cfg.ConnConfig.Tracer = &afterQuery{match: "FROM context_dream_links", do: func() { on.Store(true) }}
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()

	if _, err := GenerateDailyReport(ctx, traced, r, aplScopeA1); err != nil {
		t.Fatalf("GenerateDailyReport: %v", err)
	}
	aplSettle(t, ctx, pool, rec)
	if sent, _ := w.calls(); len(sent) != 1 {
		t.Fatalf("the backend got %d calls, want 1", len(sent))
	}
	rows := aplRows(t, ctx, pool)
	if len(rows) != 1 {
		t.Fatalf("archive rows = %d, want 1 (stats %+v)", len(rows), rec.Stats())
	}
	if len(rows[0].blockIDs) != 0 || !slices.Equal(rows[0].scopes, []string{aplScopeA1}) {
		t.Errorf("row scopes %v block_ids %v, want the report's scope and no block", rows[0].scopes, rows[0].blockIDs)
	}
}
