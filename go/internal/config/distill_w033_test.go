package config

import (
	"math"
	"strconv"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/promptguard"
)

// Wave A03-W03-3 — the distiller config group. The group has NO consumer yet,
// so what these tests pin is exactly what the wave shipped: the defaults that
// make a vanilla install inert, the two fail-closed enums (V22 scope, V23
// sensitivity floor), the prompt-budget coupling (V24) and the counter floors
// (V25).
//
// Every check runs through fromSources — the same typed parser an env var or a
// settings row takes — never a hand-built struct, so a shape the parser would
// have rejected earlier cannot pass here and look like a validator statement.

// TestDistillDefaultsAreInert pins the posture, not the numbers: a stock
// install must have the arm off and a sensitivity that no public-eligible
// backend clears. Those two are the ones that would be a SECURITY difference
// if they drifted, which is why they are asserted by value and the rest of the
// group is asserted as "validates clean".
func TestDistillDefaultsAreInert(t *testing.T) {
	d := Defaults().Distill
	if d.Enabled {
		t.Errorf("distill.enabled default = true, want false — a vanilla ctx install has no agent runtime next to it (E03-1) and must not accumulate a run journal")
	}
	if d.BlockSensitivity != backends.SensCredentials {
		t.Errorf("distill.block_sensitivity default = %q, want %q (decision E03-7: \"configurable, default: like credentials\")",
			d.BlockSensitivity, backends.SensCredentials)
	}
	if d.Scope != "" {
		t.Errorf("distill.scope default = %q, want empty — empty IS the inheritance path over scheduler.home_scope", d.Scope)
	}
	if issues := Validate(validCfg(t, map[string]string{})); len(issuesOnPrefix(issues, "distill.")) != 0 {
		t.Errorf("the registry defaults do not validate clean: %v", issuesOnPrefix(issues, "distill."))
	}
}

// TestDistillScopeRefusesShared is V22. "shared" is the one scope name that
// would carry FOREIGN transcript content across the tenant border, and the
// refusal is fatal (boot drops the override / the settings PUT is a 422) rather
// than a warn, because the value is only ever read by a write path.
//
// The normalization half is not decoration: without trim+lower a value like
// " Shared " walks past a plain equality check and reaches the arm as a scope
// the storage layer will happily accept.
//
// The empty string stays legal and is asserted next to it — it is the DEFAULT
// and the inheritance path, so a check that also refused it would have made the
// group unusable while looking stricter.
func TestDistillScopeRefusesShared(t *testing.T) {
	for _, tc := range []struct {
		scope string
		want  Severity
	}{
		{"shared", SeverityError},
		{"  SHARED  ", SeverityError}, // normalization: no bypass by case or padding
		{"", -1},                      // the inheritance path (default)
		{"private", -1},               // an ordinary operator scope
		{"team-a", -1},
	} {
		c := validCfg(t, map[string]string{"distill.scope": tc.scope})
		issues := Validate(c)
		if got := severityFor(issues, "distill.scope"); got != tc.want {
			t.Errorf("distill.scope %q severity = %v, want %v: %v", tc.scope, got, tc.want, issuesOn(issues, "distill.scope"))
		}
	}

	// Normalization happens IN PLACE (the V14/V20 pattern), so a consumer
	// added later reads the canonical form and never re-derives it.
	c := validCfg(t, map[string]string{"distill.scope": "  Private  "})
	Validate(c)
	if c.Distill.Scope != "private" {
		t.Errorf("distill.scope after Validate = %q, want %q (normalized in place)", c.Distill.Scope, "private")
	}
}

// TestDistillBlockSensitivityFloor is V23. The type parser already rejects
// anything outside the four defined levels, so the statement here is the FLOOR:
// public is refused, the three levels at or above internal are accepted.
//
// "personal" is asserted as an ACCEPT on purpose. It sits below the credentials
// default, i.e. it is a downgrade — and the group deliberately carries NO
// guard:"sensitivity-downgrade" tag, so lowering to it is one plain write.
// Adding that guard would turn this accept into a confirm dance.
func TestDistillBlockSensitivityFloor(t *testing.T) {
	for _, tc := range []struct {
		sens string
		want Severity
	}{
		{"public", SeverityError}, // rank 0, below the internal floor
		{"internal", -1},          // the floor itself
		{"personal", -1},          // a downgrade from the default, unguarded on purpose
		{"credentials", -1},       // the E03-7 default
	} {
		issues := Validate(validCfg(t, map[string]string{"distill.block_sensitivity": tc.sens}))
		if got := severityFor(issues, "distill.block_sensitivity"); got != tc.want {
			t.Errorf("distill.block_sensitivity %q severity = %v, want %v: %v",
				tc.sens, got, tc.want, issuesOn(issues, "distill.block_sensitivity"))
		}
	}
}

// TestDistillDefaultsFitPromptBudget is the STATIC half of the distill prompt
// budget — the gate that promptguard's own TestPromptBudgetsCoverPipelineConstants
// runs for every other foreign-text pipeline and structurally cannot run for
// this one: the distiller's item cap and item count are settings keys, and the
// F1 layering rule forbids promptguard (external test package included) from
// importing config. The gate therefore lives on this side of the border, where
// both halves are visible and the import direction config -> promptguard is the
// allowed one.
//
// It says what the sibling gate says, in V24's arithmetic
// (distillPromptWorstCase): the pipeline's worst case of prose as the budget
// pass renders it — item count x (item cap + chunk markup + separator) plus
// the system prompt with its rule — must fit its budget, and it goes red the
// day a default grows without its budget growing with it. The two reserves are
// held to the rendering by TestDistillBudgetReservesCoverTheRendering
// (internal/events). Measured against its falsifying mutation:
// distill.rows_per_call default 12 puts the worst case at 52 124 runes against
// 24 000.
func TestDistillDefaultsFitPromptBudget(t *testing.T) {
	d := Defaults().Distill
	worst := distillPromptWorstCase(d.RowsPerCall, d.MaxRowRunes)
	if worst > int64(promptguard.BudgetDistill) {
		t.Errorf("distill-insights worst case = %d runes (%d x (%d + markup %d + separator %d) + system %d), budget %d.\n"+
			"A cap grew without its budget: either lower the default again, or raise "+
			"promptguard.BudgetDistill AND re-check it against the smallest context window "+
			"the digest role's chain can resolve to.",
			worst, d.RowsPerCall, d.MaxRowRunes, DistillChunkMarkupReserve, promptguard.PartSeparatorRunes,
			DistillSystemReserve, promptguard.BudgetDistill)
	}
}

// TestDistillBudgetCoupling is V24, the OPERATOR half of the same budget. The
// static gate above covers the compiled defaults; this covers a live OVERRIDE,
// which is the half no compile-time gate can see — a settings write can outgrow
// a budget the defaults still fit, and the symptom would be a silently cut
// prompt instead of a refused write.
//
// The 12 is the design's own falsifying probe. The reverse direction (a raised
// max_row_runes at the default batch size) is asserted next to it so the check
// is pinned as a PRODUCT, not as a per-key ceiling.
func TestDistillBudgetCoupling(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sources map[string]string
		field   string
		want    Severity
	}{
		{"defaults fit", map[string]string{}, "distill.rows_per_call", -1},
		{"batch size over budget", map[string]string{"distill.rows_per_call": "12"}, "distill.rows_per_call", SeverityError},
		{"row cap over budget", map[string]string{"distill.max_row_runes": "20000"}, "distill.rows_per_call", SeverityError},
		{"both lowered stays clean", map[string]string{"distill.rows_per_call": "10", "distill.max_row_runes": "2000"}, "distill.rows_per_call", -1},
		// Sizes whose product wraps int64 to a prompt that fits (#733). Each
		// size past the budget is refused before any product is taken. 2^32 x
		// 2^32 is 0, which the earlier form (rows x cap + 400) accepted. The
		// other two wrap the product of this form: 2 rows of a cap whose row
		// cost is 2^63, and 2^56 rows whose row cost is 256 (cap 104 at the
		// shipped reserves).
		{"a product that wraps int64", map[string]string{"distill.rows_per_call": "4294967296", "distill.max_row_runes": "4294967296"}, "distill.rows_per_call", SeverityError},
		{"a row cost that wraps int64", map[string]string{"distill.rows_per_call": "2",
			"distill.max_row_runes": strconv.FormatInt(math.MaxInt64-DistillChunkMarkupReserve-int64(promptguard.PartSeparatorRunes)+1, 10)}, "distill.rows_per_call", SeverityError},
		{"a row count that wraps int64", map[string]string{"distill.rows_per_call": strconv.FormatInt(1<<56, 10),
			"distill.max_row_runes": strconv.Itoa(256 - DistillChunkMarkupReserve - promptguard.PartSeparatorRunes)}, "distill.rows_per_call", SeverityError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues := Validate(validCfg(t, tc.sources))
			if got := severityFor(issues, tc.field); got != tc.want {
				t.Errorf("severity on %s = %v, want %v: %v", tc.field, got, tc.want, issuesOn(issues, tc.field))
			}
		})
	}

}

// TestDistillBudgetDropsOnlyTheOffendingOverride: a stored override of either
// key of V24 that breaks the budget is withdrawn alone when the settings are
// built, and the other DB overrides of the generation stay (#733). V24 used to
// report on distill.rows_per_call only, so an override of max_row_runes could
// not be attributed and Build withdrew every DB override.
func TestDistillBudgetDropsOnlyTheOffendingOverride(t *testing.T) {
	resetBuildEnv(t)
	for _, o := range []Override{
		{Key: "distill.max_row_runes", Value: "5000"},
		{Key: "distill.rows_per_call", Value: "6"},
	} {
		c, issues := Build([]Override{o, {Key: "rerank.blend_weight", Value: "0.7"}}, nil)
		if HasErrors(issues) {
			t.Fatalf("%s = %s: the override layer produced errors: %v", o.Key, o.Value, issues)
		}
		if c.Source(o.Key) == SourceSettings {
			t.Errorf("%s = %s breaks the budget and stayed applied", o.Key, o.Value)
		}
		if c.Source("rerank.blend_weight") != SourceSettings || c.Rerank.BlendWeight != 0.7 {
			t.Errorf("%s = %s: the unrelated override rerank.blend_weight was withdrawn with it (source %q): %v",
				o.Key, o.Value, c.Source("rerank.blend_weight"), issues)
		}
	}
}

// TestDistillBudgetWithdrawsOnlyTheOverrideThatFailsAlone: V24 puts its issue
// on both keys of the coupling, so a stored pair that breaks the budget names
// both. The build tries each alone on the rest of the generation first and
// withdraws only the one that breaks the budget there; both go only when each
// holds alone and their pair does not (#733, review of #740). Base: a stored
// rows_per_call of 4, valid beside the default cap, was withdrawn with a
// max_row_runes of 5 500, and the build ran with 5 and 4 000.
func TestDistillBudgetWithdrawsOnlyTheOverrideThatFailsAlone(t *testing.T) {
	type want struct {
		applied bool
		value   int
	}
	for _, tc := range []struct {
		name      string
		env       map[string]string
		rows, cap want
	}{
		// 4 x (4 000 + 152) + 2 300 = 18 908 alone; 5 x (5 500 + 152) +
		// 2 300 = 30 560 alone; the pair 24 908, all against 24 000.
		{"one fails alone", nil, want{true, 4}, want{false, 4000}},
		// On an env base of 1 row at 1 000 runes: 5 rows alone 8 060, 5 000
		// runes alone 7 452, the pair 28 060.
		{"only the pair fails", map[string]string{"CTX_DISTILL_ROWS_PER_CALL": "1", "CTX_DISTILL_MAX_ROW_RUNES": "1000"},
			want{false, 1}, want{false, 1000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetBuildEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			rows, maxRowRunes := "4", "5500"
			if tc.env != nil {
				rows, maxRowRunes = "5", "5000"
			}
			c, issues := Build([]Override{
				{Key: "distill.rows_per_call", Value: rows},
				{Key: "distill.max_row_runes", Value: maxRowRunes},
				{Key: "rerank.blend_weight", Value: "0.7"},
			}, nil)
			if HasErrors(issues) {
				t.Fatalf("the override layer produced errors: %v", issues)
			}
			for _, k := range []struct {
				key  string
				want want
				got  int
			}{
				{"distill.rows_per_call", tc.rows, c.Distill.RowsPerCall},
				{"distill.max_row_runes", tc.cap, c.Distill.MaxRowRunes},
			} {
				if applied := c.Source(k.key) == SourceSettings; applied != k.want.applied || k.got != k.want.value {
					t.Errorf("%s: applied %v, value %d; want applied %v, value %d (%v)", k.key, applied, k.got, k.want.applied, k.want.value, issues)
				}
				if c.RowRefused(k.key) == k.want.applied {
					t.Errorf("%s: refused %v, want %v", k.key, c.RowRefused(k.key), !k.want.applied)
				}
			}
			if c.Source("rerank.blend_weight") != SourceSettings {
				t.Errorf("the unrelated override rerank.blend_weight was withdrawn: %v", issues)
			}
		})
	}
}

// TestDistillCounterFloors is V25. Two readings of zero are kept apart on
// purpose, and this table is where that separation is stated: the sizing keys
// have no safe zero (each would be a second, silent off-switch that renders as
// a configured size), while spend_max_calls' 0 is the documented kill switch
// and both retention zeroes are the documented keep-forever no-op.
//
// The counted keys need their own check because the generic V17 walk is TYPED —
// it visits duration keys only, and every key here is a plain int.
func TestDistillCounterFloors(t *testing.T) {
	for _, tc := range []struct {
		key  string
		bad  string
		good string
	}{
		{"distill.rows_per_call", "0", "1"},
		{"distill.max_row_runes", "0", "1"},
		{"distill.rows_per_read", "0", "1"},
		{"distill.max_sessions_per_run", "0", "1"},
		{"distill.max_block_runes", "0", "1"},
		{"distill.breaker_failures", "0", "1"}, // 0 would stand open before the first attempt
		{"distill.min_row_runes", "-1", "0"},
		{"distill.initial_backfill_rows", "-1", "0"},
		{"distill.spend_max_calls", "-1", "0"}, // 0 = documented kill switch
		// Wave W-L3 (amendment C4-2 A.4 b): the shard cap reads its 0 exactly
		// like spend_max_calls reads its own — the axis is off, the chain opens
		// with the material. A negative is refused for the house reason: it
		// renders as a configured size while acting as an off-switch.
		{"distill.max_blocks_per_root", "-1", "0"},
		{"distill.retention_days", "-1", "0"},  // 0 = documented keep-forever
		{"distill.seen_retention_days", "-1", "0"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			issues := Validate(validCfg(t, map[string]string{tc.key: tc.bad}))
			if got := severityFor(issues, tc.key); got != SeverityError {
				t.Errorf("%s = %s severity = %v, want SeverityError: %v", tc.key, tc.bad, got, issuesOn(issues, tc.key))
			}
			issues = Validate(validCfg(t, map[string]string{tc.key: tc.good}))
			if got := severityFor(issues, tc.key); got != -1 {
				t.Errorf("%s = %s (the documented boundary) reported %v, want no issue: %v",
					tc.key, tc.good, got, issuesOn(issues, tc.key))
			}
		})
	}
}

// TestDistillKeysAreGlobalOnly pins the tenancy classification of the whole
// group at once. The registry's fail-closed default would already produce it,
// but the STATEMENT is stronger than the default and belongs in a test: the
// arm holds exactly ONE scope for read and write and never iterates tenants —
// distillScope resolves that scope out of the _global snapshot — so a
// tenant-overridable tag would promise a per-tenant reading that no tick ever
// performs, and it is the shape in which a cross-tenant write path arrives.
func TestDistillKeysAreGlobalOnly(t *testing.T) {
	seen := 0
	for _, e := range registry() {
		if len(e.Key) < 8 || e.Key[:8] != "distill." {
			continue
		}
		seen++
		if e.Tenancy != TenancyGlobalOnly {
			t.Errorf("%s tenancy = %q, want %q — the arm does not iterate tenants (design/03 §5.4)", e.Key, e.Tenancy, TenancyGlobalOnly)
		}
	}
	if seen == 0 {
		t.Fatal("no distill.* key in the registry — the group did not reach GET /api/settings")
	}
}

// TestDistillCategoryStaysReserved is V27, the reconciliation wave C2-8 owes
// derived/reserved.go ("the arm wave is where the key and the reservation have
// to be reconciled — either by pinning the key to this value or by refusing a
// distill.category outside this list"). It takes the refusing way.
//
// THE GAP IT CLOSES, measured on the pre-wave tree (2026-08-27): every value
// below — "knowledge", "beliebig", " Session-Insights " and "" — passed Validate
// with ZERO issues on the field and reached the arm unchanged. The arm's
// category is BOTH half of its upsert identity AND the reservation that answers
// 403 reserved_category to a client (handler.reservedCategoryReject over
// derived.IsReservedCategory), so an operator who moved the key moved the arm
// out of its own protection: its blocks would land in a category any key may
// upsert onto.
//
// The DIRECTION of the coupling is the point, and the accepts assert it: both
// reserved categories are legal values, so the key stays an operator's choice
// AMONG reserved names. It is never a list an operator can extend — config
// reads derived.ReservedCategories, and nothing an operator writes adds to it.
func TestDistillCategoryStaysReserved(t *testing.T) {
	for _, tc := range []struct {
		category string
		want     Severity
	}{
		{"knowledge", SeverityError}, // a real, client-writable category
		{"beliebig", SeverityError},  // any unreserved name
		{"", SeverityError},          // the empty category: outside every reservation
		{"session-insights", -1},     // the default, the insight arm's own
		{"catalog", -1},              // the catalogue arm's own
		{"  Session-Insights  ", -1}, // normalization, not a bypass
	} {
		c := validCfg(t, map[string]string{"distill.category": tc.category})
		issues := Validate(c)
		if got := severityFor(issues, "distill.category"); got != tc.want {
			t.Errorf("distill.category %q severity = %v, want %v: %v",
				tc.category, got, tc.want, issuesOn(issues, "distill.category"))
		}
	}

	// Normalization IN PLACE (the V22 pattern), and here it carries more than
	// tidiness: the value becomes the block's category verbatim, so a padded or
	// shift-keyed spelling would create a category that READS reserved and is
	// not — byte-exactly the state IsReservedCategory folds case to prevent on
	// the client side.
	c := validCfg(t, map[string]string{"distill.category": "  Session-Insights  "})
	Validate(c)
	if c.Distill.Category != "session-insights" {
		t.Errorf("distill.category after Validate = %q, want %q (normalized in place)",
			c.Distill.Category, "session-insights")
	}
}

// issuesOnPrefix collects every issue whose field starts with prefix — the
// group-wide form of issuesOn, used to assert that a whole group validates
// clean rather than one key at a time.
func issuesOnPrefix(issues []Issue, prefix string) []Issue {
	var out []Issue
	for _, is := range issues {
		if len(is.Field) >= len(prefix) && is.Field[:len(prefix)] == prefix {
			out = append(out, is)
		}
	}
	return out
}
