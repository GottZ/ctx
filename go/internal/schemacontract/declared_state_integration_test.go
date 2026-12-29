//go:build integration

package schemacontract

import (
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

// TestCheck_AConstraintNotValid: a constraint of ctx that somebody dropped and
// added again NOT VALID has its declared definition and does not say so of the
// rows that came in between. The one migration 144 leaves so is as declared,
// and validated it is too.
func TestCheck_AConstraintNotValid(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	again := func(table, name string) []string {
		return []string{`ALTER TABLE ` + table + ` DROP CONSTRAINT ` + name,
			`ALTER TABLE ` + table + ` ADD CONSTRAINT ` + name + ` ` + constraintDef(t, pool, name) + ` NOT VALID`}
	}
	const key, check = "context_dream_links_source_block_id_fkey", "ck_llm_log_one_identity"
	execAll(t, pool, again("context_dream_links", key)...)
	execAll(t, pool, again("context_llm_log", check)...) // a hypertable
	report := reportHolds(t, pool, "two added again NOT VALID", map[string]string{
		"constraint:context_dream_links." + key: "inactive_object/param",
		"constraint:context_llm_log." + check:   "inactive_object/param",
	}, nil)
	for _, d := range report.Drifts {
		follow(t, dsn, d.Detail, "are not proven. ", " (a scan")
	}
	reportHolds(t, pool, "validated", nil, nil)

	execAll(t, pool, `ALTER TABLE context_blocks VALIDATE CONSTRAINT context_blocks_sensitivity_source_check`)
	reportHolds(t, pool, "the one of migration 144 validated", nil, nil)
}

// TestCheck_ColumnDefaults: a default that is gone, another one, or one that no
// migration set changes what a write of ctx stores that leaves the column out.
func TestCheck_ColumnDefaults(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	execAll(t, pool, `ALTER TABLE context_blocks ALTER sensitivity DROP DEFAULT`, `ALTER TABLE context_blocks ALTER quality_score SET DEFAULT 2.0`,
		`ALTER TABLE context_sources ALTER file_path SET DEFAULT 'x'`)
	report := reportHolds(t, pool, "three defaults", map[string]string{
		"table:context_blocks.sensitivity":   "definition_drift/param",
		"table:context_blocks.quality_score": "definition_drift/param",
		"table:context_sources.file_path":    "definition_drift/param",
	}, nil)
	for object, want := range map[string]string{
		"table:context_blocks.sensitivity":   "default: manifest='credentials'::text live=(none)",
		"table:context_blocks.quality_score": "default: manifest=1.0 live=2.0",
		"table:context_sources.file_path":    "default: manifest=(none) live='x'::text",
	} {
		if d := findDrift(report.Drifts, object); d == nil || d.Detail != want {
			t.Errorf("%s: %+v, want the detail %q", object, d, want)
		}
	}
	execAll(t, pool, `ALTER TABLE context_blocks ALTER sensitivity SET DEFAULT 'credentials'::text`, `ALTER TABLE context_blocks ALTER quality_score SET DEFAULT 1.0`,
		`ALTER TABLE context_sources ALTER file_path DROP DEFAULT`)
	reportHolds(t, pool, "as declared again", nil, nil)
}

// TestManifestReadsEveryKindTheChainMakes: ctx makes tables and indexes and no
// view, sequence, partitioned table or type of its own, so the contract reads
// none (docs/operations.md, "What the contract does not name"). A migration that
// brings the first one of a kind has to teach it to the contract.
func TestManifestReadsEveryKindTheChainMakes(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	var other []string
	if err := pool.QueryRow(t.Context(), `
		SELECT COALESCE(array_agg(o.what), '{}') FROM (
		    SELECT 'pg_class', c.oid, c.relkind::text || ' ' || c.relname FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND c.relkind NOT IN ('r', 'i', 'c')
		    UNION ALL
		    SELECT 'pg_type', y.oid, 'type ' || y.typname FROM pg_type y WHERE y.typnamespace = 'public'::regnamespace AND y.typtype IN ('d', 'e', 'r')
		) o(catalog, oid, what)
		 WHERE NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = o.catalog::regclass AND d.objid = o.oid AND d.deptype = 'e')`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Errorf("the chain makes what the contract does not read: %v", other)
	}
}
