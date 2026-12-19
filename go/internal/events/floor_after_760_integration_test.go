//go:build integration

// The rules of #762 on the background sends #760 brought (issues #750,
// #758): the topic labels, the 03:00 daily report and the re-embed
// migration's rounds. Fixture and wire are bgSetup's (tenant tfb owns tfb:a,
// its configuration scope, tfb:m and tfb:x; tfc owns tfc:a and has no rows).
//
//   - #758: tfb's admin floors a scope with a row at tfb:m (tenant_row), or
//     the operator at _global (global_row), through the API; the row's level
//     is then broken past it, to one the binary cannot read. The send of that
//     floor does not happen: the tenant is skipped, and for the _global row,
//     the lower bound of every tenant, no tenant sends.
//   - the lower bound (the owner's decision of 2026-12-19): the operator
//     floors tfb:a at _global, and tfb's admin at tfb:a, the configuration
//     scope, writes a row that names it lower or leaves it out. The 03:00
//     report of tfb does not go below the operator's level. The labels and
//     the migration started from the base before #762 as well
//     (topic_labels_keep_the_global_floor of #760, and the migration's
//     control here).
//
// RED on origin/root 3e1133cc (#760 without #762): every subtest except the
// migration's lower bound, a control. Green on the merge of root into #762:
// the owner fold reads every generation it folds with settings.RefusedRow,
// the base included, and config.Build raises a tenant's floor by the _global
// row.
//
//	go test -tags=integration ./internal/events/ -run TestFloorOfTheBackgroundOf760 -count=1 -v
package events_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/topiclabel"
)

// afBroken is the stored floor {scope: "bogus"}, a level the binary cannot
// read, in the form PUT /api/settings stores a floor (a JSON string).
func afBroken(scope string) string {
	inner, _ := json.Marshal(map[string]string{scope: "bogus"})
	raw, _ := json.Marshal(string(inner))
	return string(raw)
}

// afWriteBroken floors scope to level where (tenant_row: tfb's admin, at
// tfb:m; global_row: the operator, at _global) and breaks the row's level.
func (f *bgFixture) afWriteBroken(t *testing.T, where, scope, level string) {
	t.Helper()
	value := `{"` + scope + `":"` + level + `"}`
	if where == "global_row" {
		f.put(t, f.operatorKey(t), bgFloorKey, value, store.GlobalScope)
		f.breakRow(t, bgFloorKey, store.GlobalScope, afBroken(scope))
		return
	}
	f.put(t, f.adminKey(t, "tfb-admin", bgHome, f.tenant), bgFloorKey, value, bgHome)
	f.breakRow(t, bgFloorKey, bgHome, afBroken(scope))
}

func TestFloorOfTheBackgroundOf760(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()

	for _, where := range []string{"tenant_row", "global_row"} {
		// The labels: one topic per scope, the digest backend takes public
		// only, the row floors tfb:x to internal.
		t.Run("topic_labels_"+where+"_unknown_level", func(t *testing.T) {
			f, w := bgSetup(t, "CTX_GRAPH_OVERVIEW_ENABLED", "true", "CTX_GRAPH_OVERVIEW_LABEL_MIN_TOPICS", "1"), bgNewWire(t)
			for _, scope := range []string{bgFloored, bgFirst, "shared"} {
				var core []string
				for i := range 3 {
					core = append(core, f.block(t, scope, fmt.Sprintf("bg af label %s title %d", scope, i), bgPublic, nil))
				}
				f.topic(t, scope, core)
			}
			f.afWriteBroken(t, where, bgFloored, "internal")
			s := f.scheduler(t, w, backends.RoleDigest)
			states := s.LabelTopicsForTest(ctx)
			t.Logf("label states %v", states)
			if w.got("/api/chat", "bg af label "+bgFloored+" title") {
				t.Errorf("the public-only digest backend received the titles of %s, whose floor row could not take effect", bgFloored)
			}
			if w.got("/api/chat", "bg af label "+bgFirst+" title") {
				t.Error("tfb's floor could not be read, and the label arm sent the titles of its unfloored topic all the same")
			}
			if !slices.Contains(states, topiclabel.StateFloorUnreadable) {
				t.Errorf("label states %v do not say that a floor could not be read", states)
			}
			if where == "tenant_row" && !w.got("/api/chat", "bg af label shared title") {
				t.Error("premise: the label arm did not label the default tenant's topic")
			}
			if where == "global_row" && w.got("/api/chat", "bg af label shared title") {
				t.Error("the operator's floor row could not be read, and the label arm labelled the default tenant's topic all the same")
			}
		})

		// The 03:00 report: the digest backend takes internal and nothing
		// above, the row floors tfb:a, tfb's report scope, to personal.
		t.Run("daily_report_"+where+"_unknown_level", func(t *testing.T) {
			f, w := bgSetup(t), bgNewWire(t)
			f.block(t, bgFirst, "bg af daily tfb block", bgPublic, nil)
			f.block(t, bgLoose, "bg af daily tfc block", bgPublic, nil)
			f.afWriteBroken(t, where, bgFirst, "personal")
			s, _ := f.schedulerRows(t, w.row("bg-digest", backends.TrustNonPersonal, 100, backends.RoleDigest))
			s.DailyReportsForTest(ctx)
			if w.got("/api/chat", "bg af daily tfb block") {
				t.Error("the digest backend received tfb's report, whose floor row could not take effect")
			}
			if where == "tenant_row" && !w.got("/api/chat", "bg af daily tfc block") {
				t.Error("premise: the report of tfc (no rows) did not reach the digest backend")
			}
			if where == "global_row" && w.got("/api/chat", "bg af daily tfc block") {
				t.Error("the operator's floor row could not be read, and tfc's report went to the digest backend all the same")
			}
		})

		// The migration's rounds: one row, to_backend, takes public only; the
		// row floors tfb:x to internal. A floor that cannot be read stops the
		// cycle for every tenant.
		t.Run("embed_migration_"+where+"_unknown_level", func(t *testing.T) {
			f, w := bgSetup(t), bgNewWire(t)
			floored := f.block(t, bgFloored, "bg af migrate floored tfb:x", bgPublic, bgVec(5))
			f.block(t, "shared", "bg af migrate control shared", bgPublic, bgVec(5))
			f.afWriteBroken(t, where, bgFloored, "internal")
			f.migration(t, "bg-next")
			s, _ := f.schedulerRows(t, w.nextRow("bg-next", backends.TrustPublic, 100))
			full := s.RunEmbedMigrationForTest(ctx)
			t.Logf("cycle full=%v", full)
			if w.got("/api/embed", "bg af migrate floored tfb:x") || f.migrated(t, floored) {
				t.Error("the public-only row received the block of tfb:x, whose floor row could not take effect")
			}
			if n := w.calls("/api/embed"); n != 0 {
				t.Errorf("a floor row could not be read, and the cycle sent %d embed calls all the same", n)
			}
		})
	}

	// The lower bound on the 03:00 report.
	for _, c := range []struct{ name, row string }{
		{"row_lower", `{"` + bgFirst + `":"public"}`},
		{"row_omits", `{"` + bgHome + `":"personal"}`},
	} {
		t.Run("daily_report_keeps_the_global_floor_"+c.name, func(t *testing.T) {
			f, w := bgSetup(t), bgNewWire(t)
			f.block(t, bgFirst, "bg af daily tfb block", bgPublic, nil)
			f.block(t, bgLoose, "bg af daily tfc block", bgPublic, nil)
			f.put(t, f.operatorKey(t), bgFloorKey, `{"`+bgFirst+`":"personal"}`, store.GlobalScope)
			f.put(t, f.adminKey(t, "tfb-admin-a", bgFirst, f.tenant), bgFloorKey, c.row, bgFirst)
			s, _ := f.schedulerRows(t, w.row("bg-digest", backends.TrustNonPersonal, 100, backends.RoleDigest))
			s.DailyReportsForTest(ctx)
			if !w.got("/api/chat", "bg af daily tfc block") {
				t.Fatal("premise: the report of tfc did not reach the digest backend")
			}
			if w.got("/api/chat", "bg af daily tfb block") {
				t.Error("the digest backend, which takes internal only, received tfb's report of tfb:a, which the operator floored to personal")
			}
		})

		// A control: the migration's router starts from the base.
		t.Run("embed_migration_keeps_the_global_floor_"+c.name, func(t *testing.T) {
			f, w := bgSetup(t), bgNewWire(t)
			floored := f.block(t, bgFirst, "bg af migrate floored tfb:a", bgPublic, bgVec(5))
			control := f.block(t, bgFloored, "bg af migrate control tfb:x", bgPublic, bgVec(5))
			f.put(t, f.operatorKey(t), bgFloorKey, `{"`+bgFirst+`":"internal"}`, store.GlobalScope)
			f.put(t, f.adminKey(t, "tfb-admin-a", bgFirst, f.tenant), bgFloorKey, c.row, bgFirst)
			f.migration(t, "bg-next")
			s, _ := f.schedulerRows(t, w.nextRow("bg-next", backends.TrustPublic, 100))
			s.RunEmbedMigrationForTest(ctx)
			if !f.migrated(t, control) {
				t.Fatal("premise: the migration did not migrate the unfloored block of tfb:x")
			}
			if w.got("/api/embed", "bg af migrate floored tfb:a") || f.migrated(t, floored) {
				t.Error("the public-only row received the block of tfb:a, which the operator floored to internal")
			}
		})
	}
}
