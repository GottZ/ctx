//go:build integration

// Issue #452, the sensitivity audit's attempt without a verdict: the
// classifier's answer did not parse, and MarkAuditAttempt stamps the block so
// that the audit asks about it again only after the retry cooldown. The stamp
// is about the title and the content the classifier was asked about: a text
// written while it answered, or later within the cooldown, was in no attempt
// and must not wait it out.
//
// The window is the classify seam, as in TestAuditTitleSwap; the writes are
// the production ones (store.UpdateBlock). The tests observe the pick set of
// the next audit run (store.PickAuditBlocks with the run's own cooldown).
//
//	go test -tags=integration ./internal/events/ -run TestAuditAttempt -count=1 -v
package events

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestAuditAttemptFollowsTheText_Integration(t *testing.T) {
	const tenantScope = "i452-attempt"
	str := func(s string) *string { return &s }
	newContent := store.UpdateBlockData{Content: str("prose written after the question")}
	newTitle := store.UpdateBlockData{Title: str("title written after the question")}
	newTags := store.UpdateBlockData{Tags: []string{"field-work"}}
	for _, tc := range []struct {
		name          string
		during, after *store.UpdateBlockData
		picked        bool
	}{
		{"nothing written", nil, nil, false},
		{"content written while the classifier answers", &newContent, nil, true},
		{"title written while the classifier answers", &newTitle, nil, true},
		{"tags written while the classifier answers", &newTags, nil, false},
		{"content written within the retry cooldown", nil, &newContent, true},
		{"title written within the retry cooldown", nil, &newTitle, true},
		{"tags written within the retry cooldown", nil, &newTags, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx := context.Background()
			cfgStore := config.NewStore(&config.Config{
				Pool:      config.PoolConfig{LLMAuditMinSensitivity: backends.SensInternal},
				Scheduler: config.SchedulerConfig{HomeScope: "private"},
			})
			s := NewScheduler(pool, cfgStore, backends.NewPool(nil, nil), StartupConfig{})
			b, err := store.UpsertBlock(ctx, pool, "learnings", "harmless title", "ordinary prose", nil, nil, tenantScope, true, store.SensitivityWrite{}, "")
			if err != nil {
				t.Fatalf("store: %v", err)
			}
			write := func(data *store.UpdateBlockData) {
				if data == nil {
					return
				}
				if _, _, err := store.UpdateBlock(ctx, pool, b.ID, *data, []string{tenantScope}); err != nil {
					t.Errorf("write: %v", err)
				}
			}
			asked := 0
			s.classify = func(context.Context, *pgxpool.Pool, *backends.Pool,
				string, string, string, string, string, int, llm.Admission) (bool, error) {
				if asked++; asked == 1 {
					write(tc.during)
				}
				return false, fmt.Errorf("scripted: %w", llm.ErrClassifyParse)
			}
			bt := backgroundTenant{scope: tenantScope, owned: []string{tenantScope}}
			if abort := s.auditTenantScope(ctx, bt, false, 1); abort {
				t.Fatalf("audit aborted: %+v", s.SensitivityAuditStatus())
			}
			if st := s.SensitivityAuditStatus(); asked != 1 || st.NoVerdict != 1 {
				t.Fatalf("precondition: asked %d time(s), status %+v; want one question and one attempt without a verdict", asked, st)
			}
			write(tc.after)

			picks, err := store.PickAuditBlocks(ctx, pool, tenantScope, auditRetryCooldown, 10, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(picks) == 1; got != tc.picked {
				t.Errorf("the next run picks %d block(s), want the block picked: %v", len(picks), tc.picked)
			}
		})
	}
}

// TestAuditAttemptStampOfAVerdictStays_Integration: sensitivity_audited_at of
// a classified block is the time of its verdict, not a retry stamp. A text
// change leaves it, as it leaves the classification.
func TestAuditAttemptStampOfAVerdictStays_Integration(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "i452-verdict"
	b, err := store.UpsertBlock(ctx, pool, "learnings", "harmless title", "ordinary prose", nil, nil, scope, true, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	picks, err := store.PickAuditBlocks(ctx, pool, scope, auditRetryCooldown, 1, false)
	if err != nil || len(picks) != 1 {
		t.Fatalf("pick: %d row(s), %v", len(picks), err)
	}
	if applied, err := store.ApplyAuditVerdict(ctx, pool, b.ID, backends.SensInternal, picks[0].ContentMD5, picks[0].TitleMD5); err != nil || !applied {
		t.Fatalf("verdict: applied=%v err=%v", applied, err)
	}
	content := "other prose"
	if _, _, err := store.UpdateBlock(ctx, pool, b.ID, store.UpdateBlockData{Content: &content}, []string{scope}); err != nil {
		t.Fatalf("write: %v", err)
	}
	var source string
	var stamped bool
	if err := pool.QueryRow(ctx, `SELECT sensitivity_source, sensitivity_audited_at IS NOT NULL FROM context_blocks WHERE id = $1`, b.ID).
		Scan(&source, &stamped); err != nil {
		t.Fatal(err)
	}
	if source != "llm-audit" || !stamped {
		t.Errorf("after a content write: source=%s audited_at set=%v, want llm-audit with its time", source, stamped)
	}
}
