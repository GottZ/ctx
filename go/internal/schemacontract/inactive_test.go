package schemacontract

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// The pure half of issue #753: how Diff classifies what Introspect reads as
// not in effect. The integration tests make the states the operator's way.

func TestDiff_InvalidIndexOfTheDeclaredDefinition(t *testing.T) {
	const def = "CREATE INDEX idx_a ON public.t USING btree (a)"
	m := Manifest{Indexes: map[string]IndexSpec{"idx_a": {DefHash: "h"}}}
	for _, c := range []struct {
		name   string
		inv    InvalidIndex
		ht     []string
		sev    Severity
		says   []string
		denies []string
	}{
		{"leftover, ready", InvalidIndex{Table: "public.t", TableName: "t", Def: def, Ready: true}, nil, SeverityBreaking,
			[]string{"INVALID", "indisready=true", "DROP INDEX CONCURRENTLY public.idx_a", "CREATE INDEX CONCURRENTLY idx_a ON public.t USING btree (a)"}, nil},
		{"leftover, not ready", InvalidIndex{Table: "public.t", TableName: "t", Def: def}, nil, SeverityBreaking,
			[]string{"indisready=false"}, nil},
		{"leftover on a hypertable", InvalidIndex{Table: "public.t", TableName: "t", Def: def, Ready: true}, []string{"t"}, SeverityBreaking,
			[]string{"DROP INDEX public.idx_a", def, "transaction_per_chunk"}, []string{"CONCURRENTLY public.idx_a", "CREATE INDEX CONCURRENTLY"}},
		{"being built, seen", InvalidIndex{Table: "public.t", TableName: "t", Def: def, Building: true, Build: "CREATE INDEX CONCURRENTLY, phase building index: scanning table"}, nil, SeverityParam,
			[]string{"being built", "phase building index"}, []string{"DROP INDEX"}},
		{"being built, hidden", InvalidIndex{Table: "public.t", TableName: "t", Def: def, Building: true}, nil, SeverityParam,
			[]string{"being built", "cannot read", "public.t", "DROP INDEX CONCURRENTLY public.idx_a"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			m.Hypertables = c.ht
			live := LiveSnapshot{
				Indexes:        map[string]IndexSpec{"idx_a": {DefHash: "h"}},
				InvalidIndexes: map[string]InvalidIndex{"idx_a": c.inv},
				Hypertables:    c.ht,
			}
			drifts := Diff(m, live)
			if len(drifts) != 1 || drifts[0].Class != ClassInactiveObject || drifts[0].Severity != c.sev || drifts[0].Object != "index:idx_a" {
				t.Fatalf("drifts %+v, want one inactive_object/%s on index:idx_a", drifts, c.sev)
			}
			for _, s := range c.says {
				if !strings.Contains(drifts[0].Detail, s) {
					t.Errorf("detail does not name %q: %s", s, drifts[0].Detail)
				}
			}
			for _, s := range c.denies {
				if strings.Contains(drifts[0].Detail, s) {
					t.Errorf("detail names %q: %s", s, drifts[0].Detail)
				}
			}
		})
	}
}

// An invalid index of another definition is not ctx's index: a definition
// drift as before, its detail names the state, nothing advises to drop it. An
// invalid index the manifest does not know (an aborted REINDEX
// CONCURRENTLY's _ccnew) stays unknown_object, with its state.
func TestDiff_InvalidIndexOutsideTheDeclaredDefinition(t *testing.T) {
	m := Manifest{Indexes: map[string]IndexSpec{"idx_a": {DefHash: "h"}}}
	inv := InvalidIndex{Table: "public.t", Def: "CREATE INDEX x ON public.t USING btree (b)", Ready: true}
	live := LiveSnapshot{
		Indexes:        map[string]IndexSpec{"idx_a": {DefHash: "other"}, "idx_a_ccnew": {DefHash: "h"}},
		InvalidIndexes: map[string]InvalidIndex{"idx_a": inv, "idx_a_ccnew": inv},
	}
	drifts := Diff(m, live)
	if len(drifts) != 2 {
		t.Fatalf("drifts %+v, want 2", drifts)
	}
	for _, d := range drifts {
		want := map[string]DriftClass{"index:idx_a": ClassDefinitionDrift, "index:idx_a_ccnew": ClassUnknownObject}[d.Object]
		if d.Class != want || d.Severity != SeverityParam || !strings.Contains(d.Detail, "INVALID") || strings.Contains(d.Detail, "DROP") {
			t.Errorf("%+v: want %s/param naming INVALID and no DROP", d, want)
		}
	}
}

func TestDiff_InactiveTrigger(t *testing.T) {
	m := Manifest{Triggers: map[string]TriggerSpec{"t.trg": {DefHash: "h"}}}
	for _, enabled := range []string{"D", "R"} {
		live := LiveSnapshot{Triggers: map[string]TriggerSpec{"t.trg": {DefHash: "h"}}, InactiveTriggers: map[string]string{"t.trg": enabled}}
		drifts := Diff(m, live)
		if len(drifts) != 1 || drifts[0].Class != ClassInactiveObject || drifts[0].Severity != SeverityBreaking ||
			!strings.Contains(drifts[0].Detail, "tgenabled="+enabled) || !strings.Contains(drifts[0].Detail, "ENABLE TRIGGER trg") {
			t.Errorf("tgenabled %s: drifts %+v, want one breaking inactive_object", enabled, drifts)
		}
	}
	// Of another definition: the definition drift, naming the state.
	live := LiveSnapshot{Triggers: map[string]TriggerSpec{"t.trg": {DefHash: "x"}}, InactiveTriggers: map[string]string{"t.trg": "D"}}
	if drifts := Diff(m, live); len(drifts) != 1 || drifts[0].Class != ClassDefinitionDrift || !strings.Contains(drifts[0].Detail, "does not fire") {
		t.Errorf("drifts %+v, want one definition_drift naming the state", drifts)
	}
}

func TestDiff_UnvalidatedNotNull(t *testing.T) {
	m := Manifest{Tables: map[string]TableSpec{"t": {Columns: []ColumnSpec{
		{Name: "a", Type: "timestamp with time zone", NotNull: true, Storage: "p"},
		{Name: "b", Type: "timestamp with time zone", NotNull: false, Storage: "p"},
	}}}}
	live := LiveSnapshot{
		Tables: map[string]TableSpec{"t": {Columns: []ColumnSpec{
			{Name: "a", Type: "timestamp with time zone", NotNull: true, Storage: "p"},
			{Name: "b", Type: "timestamp with time zone", NotNull: true, Storage: "p"},
		}}},
		UnvalidatedNotNull: map[string]string{"t.a": "t_a_not_null", "t.b": "t_b_not_null"},
	}
	got := map[string]Drift{}
	for _, d := range Diff(m, live) {
		got[d.Object] = d
	}
	if d := got["table:t.a"]; d.Class != ClassInactiveObject || d.Severity != SeverityParam || !strings.Contains(d.Detail, "VALIDATE CONSTRAINT t_a_not_null") {
		t.Errorf("declared not null, NOT VALID: %+v, want inactive_object/param", d)
	}
	if d := got["table:t.b"]; d.Class != ClassDefinitionDrift || !strings.Contains(d.Detail, "not_null: manifest=false live=true") || !strings.Contains(d.Detail, "NOT VALID") {
		t.Errorf("declared nullable, NOT VALID not-null live: %+v, want the not_null definition drift naming the state", d)
	}
	if len(got) != 2 {
		t.Errorf("drifts %+v, want 2", got)
	}
}

// TestDiff_AnotherIndexUnderADeclaredName: the finding says how the index that
// stands there differs and how the declared one takes its place; a parameter of
// the declared one that was tuned is no other index. (That the statements do so
// is TestAdvice_AnotherIndexUnderADeclaredName.)
func TestDiff_AnotherIndexUnderADeclaredName(t *testing.T) {
	const name = "idx_embedding_pending_sens"
	spec := Embedded().Indexes[name]
	m := Manifest{Indexes: map[string]IndexSpec{name: spec}}
	live := LiveSnapshot{Indexes: map[string]IndexSpec{name: {DefHash: "b"}},
		IndexDefs: map[string]string{name: "CREATE INDEX " + name + ` ON public."Else" USING btree (sensitivity)`}}
	drifts := Diff(m, live)
	if len(drifts) != 1 || drifts[0].Class != ClassDefinitionDrift || drifts[0].Severity != SeverityParam {
		t.Fatalf("drifts %+v, want one definition_drift/param", drifts)
	}
	for _, want := range []string{"Declared: " + spec.Def, "Live: " + live.IndexDefs[name],
		"CREATE INDEX CONCURRENTLY " + name + "_declared ON public.context_blocks", "SET LOCAL lock_timeout = '200ms'", "200ms are an example", "The swap drops the other index", "ACCESS EXCLUSIVE", `ALTER TABLE public."Else" DROP CONSTRAINT ` + name + "; END $$; Then run the swap again",
		"DROP INDEX IF EXISTS public." + name + "; ALTER INDEX public." + name + "_declared RENAME TO " + name + "; END $$",
		"The migration that builds it: "} {
		if !strings.Contains(drifts[0].Detail, want) {
			t.Errorf("detail %q lacks %q", drifts[0].Detail, want)
		}
	}
	if strings.Contains(drifts[0].Detail, "23505") {
		t.Errorf("the detail of an index that is not unique speaks of 23505: %s", drifts[0].Detail)
	}
	const unique = "uq_blocks_identity"
	if detail := otherIndexAdvice(unique, Embedded().Indexes[unique], LiveSnapshot{}); !strings.Contains(detail, "23505") || !strings.Contains(detail, "42P10") ||
		strings.Index(detail, "23505") > strings.Index(detail, "swap the two: ") {
		t.Errorf("the detail of a unique index does not say before its statements what they cost: %s", detail)
	}
	tuned := map[string]string{"ef_construction": "64"}
	live.Indexes[name] = IndexSpec{DefHash: "b", Def: strings.Replace(spec.Def, ") WHERE", ") WITH (ef_construction='64') WHERE", 1), RelOptions: tuned}
	if drifts := Diff(m, live); len(drifts) != 1 || strings.Contains(drifts[0].Detail, "RENAME") {
		t.Errorf("drifts %+v, want the parameter alone", drifts)
	}

	// What a primary key brings is not put right by an index.
	const key = "context_blocks_pkey"
	m = Manifest{Indexes: map[string]IndexSpec{key: Embedded().Indexes[key]}}
	live = LiveSnapshot{Indexes: map[string]IndexSpec{key: {DefHash: "b"}}, IndexDefs: map[string]string{key: "CREATE UNIQUE INDEX " + key + " ON context_blocks (title)"}}
	if drifts := Diff(m, live); len(drifts) != 1 || strings.Contains(drifts[0].Detail, "DROP") || !strings.Contains(drifts[0].Detail, "primary key") {
		t.Errorf("drifts %+v, want one that gives no statement", drifts)
	}
}

// TestManifestDefinitionsAreTheOnesHashed: the text of an index, which a finding
// gives as the statement to run, is the definition the contract compares; and the
// name it is built under beside another one is no longer than PostgreSQL takes.
func TestManifestDefinitionsAreTheOnesHashed(t *testing.T) {
	for name, spec := range Embedded().Indexes {
		if sha256Hex(withoutOperatorParams(name, spec.Def)) != spec.DefHash {
			t.Errorf("%s: def and def_hash are not of one definition: %s", name, spec.Def)
		}
		if len(name+besideSuffix) > 63 && migrationBuilding(name) != "" {
			t.Errorf("%s%s is cut to 63 bytes", name, besideSuffix)
		}
	}
}

// TestDiff_AnIndexCtxdReplacesItself: the definition an earlier release gave the
// name, which the daemon is about to replace, is nobody's to rename (issue #536).
func TestDiff_AnIndexCtxdReplacesItself(t *testing.T) {
	const (
		name     = "idx_embedding_pending_sens"
		before   = "CREATE INDEX " + name + " ON public.context_blocks USING btree (sensitivity, created_at, id) WHERE ((embedding IS NULL) AND (NOT is_archived) AND (NOT embed_excluded))"
		declared = "CREATE INDEX " + name + " ON public.context_blocks USING btree (sensitivity, created_at, id) WHERE ((embedding IS NULL) AND (NOT is_archived) AND (NOT embed_excluded) AND (NOT embed_parked))"
	)
	m := Manifest{Indexes: map[string]IndexSpec{name: {DefHash: sha256Hex(declared)}}}
	live := LiveSnapshot{Indexes: map[string]IndexSpec{name: {DefHash: sha256Hex(before)}}, IndexDefs: map[string]string{name: before}}
	drifts := Diff(m, live)
	if len(drifts) != 1 || drifts[0].Class != ClassDefinitionDrift || drifts[0].Severity != SeverityParam {
		t.Fatalf("drifts %+v, want one definition_drift/param", drifts)
	}
	if d := drifts[0].Detail; strings.Contains(d, "RENAME") || !strings.Contains(d, "Nothing to rename") {
		t.Errorf("detail %q, want no advice to rename", d)
	}
	if got := Embedded().Indexes[name]; !got.definedAs(sha256Hex(declared)) {
		t.Errorf("the manifest declares %s otherwise than this test", name)
	}
}

// TestMigrationBuilding: the runbook pointer of an invalid index is the
// migration of the highest version that builds it by name.
func TestMigrationBuilding(t *testing.T) {
	for name, want := range map[string]string{
		"idx_blocks_scope_updated":          "195_blocks_scope_updated_index.sql",
		"idx_blocks_scope_category_updated": "195_blocks_scope_updated_index.sql",
		"idx_embedding_hnsw":                "115_hnsw_ef_construction_canonical.sql", // built in the baseline, rebuilt by 115
		"idx_embedding_pending_sens":        "212_embed_parked.sql",
		"idx_blocks_embed_parked":           "212_embed_parked.sql",
		"idx_blocks_scope":                  "", // a prefix of names, built by none
		"context_blocks_pkey":               "", // a primary key
	} {
		if got := migrationBuilding(name); got != want {
			t.Errorf("migrationBuilding(%q) = %q, want %q", name, got, want)
		}
	}
	if got := concurrentBuild("CREATE UNIQUE INDEX u ON public.t USING btree (a)"); got != "CREATE UNIQUE INDEX CONCURRENTLY u ON public.t USING btree (a)" {
		t.Errorf("concurrentBuild(unique) = %q", got)
	}
}

// TestSecondReadPause: the pause before the second read of a leftover lasts a
// second (a build reports its new index's OID a moment after the commit that
// makes the index visible), and a caller that goes away ends it.
func TestSecondReadPause(t *testing.T) {
	start := time.Now()
	if err := recheckInvalidIndexWait(context.Background()); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if took := time.Since(start); took < time.Second {
		t.Errorf("the pause took %v, want a second", took)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	if err := recheckInvalidIndexWait(ctx); !errors.Is(err, context.Canceled) || time.Since(start) > 500*time.Millisecond {
		t.Errorf("pause of a gone caller: err=%v after %v, want context.Canceled at once", err, time.Since(start))
	}
}
