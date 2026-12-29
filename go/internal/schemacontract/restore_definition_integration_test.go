//go:build integration

// Issue #666, point 6: a store restored from a dump reported six
// definition_drift findings (the index idx_blocks_dream_eligible and five
// audit triggers) that the store the dump came from does not report.
// PostgreSQL deparses those definitions differently once they are parsed
// again from their own deparse, which is what pg_restore does: an IN list
// over a varchar column (the array cast moves into its elements), and a row
// comparison in a trigger's WHEN clause (its nested ORs become one list). The
// manifest carries the restore's form of such an object (restore_hash), and
// a live definition equal to either form is the declared one.
//
//	go test -tags=integration ./internal/schemacontract/ -run 'TestRestoredStore|TestManifestRestoreHashes' -count=1 -v
package schemacontract

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
)

// TestRestoredStoreHasNoDefinitionDrift: a migrated store and its restore
// both check clean, and a store restored from the restore as well (the
// restore's form is a fixpoint). The other direction: a definition that
// really differs from the declared one is reported on a restored store as
// on any other.
func TestRestoredStoreHasNoDefinitionDrift(t *testing.T) {
	ctx := context.Background()
	src, srcDSN := testdb.SetupTestDBWithDSN(t)
	if report, err := Check(ctx, src); err != nil || len(report.Drifts) != 0 {
		t.Fatalf("source store: drifts %+v, err %v; want none", report.Drifts, err)
	}
	dst := testdb.RestoreIntoFreshDB(t, src, srcDSN, "ctx666_restored")
	report, err := Check(ctx, dst)
	if err != nil {
		t.Fatalf("Check on the restored store: %v", err)
	}
	for _, d := range report.Drifts {
		t.Errorf("restored store: %s %s %s: %s", d.Class, d.Severity, d.Object, d.Detail)
	}

	u, err := url.Parse(srcDSN)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/ctx666_restored"
	again := testdb.RestoreIntoFreshDB(t, dst, u.String(), "ctx666_restored_twice")
	if report, err := Check(ctx, again); err != nil || len(report.Drifts) != 0 {
		t.Errorf("store restored from a restore: drifts %+v, err %v; want none", report.Drifts, err)
	}

	// A real difference on the restored store: the audit trigger of the
	// instance row without rotated_at, and the dream-eligible index with
	// another lifecycle list.
	for _, sql := range []string{
		`DROP TRIGGER trg_instance_audit_upd ON context_instance`,
		`CREATE TRIGGER trg_instance_audit_upd AFTER UPDATE OF instance_id, created_at ON context_instance FOR EACH ROW
		  WHEN ((OLD.instance_id, OLD.created_at) IS DISTINCT FROM (NEW.instance_id, NEW.created_at)) EXECUTE FUNCTION audit_instance_write()`,
		`DROP INDEX idx_blocks_dream_eligible`,
		`CREATE INDEX idx_blocks_dream_eligible ON context_blocks (scope, type_name)
		  WHERE NOT is_archived AND lifecycle_state IN ('knowledge', 'canonical')`,
	} {
		if _, err := dst.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	report, err = Check(ctx, dst)
	if err != nil {
		t.Fatalf("Check after the change: %v", err)
	}
	want := map[string]bool{"trigger:context_instance.trg_instance_audit_upd": false, "index:idx_blocks_dream_eligible": false}
	for _, d := range report.Drifts {
		if _, ok := want[d.Object]; ok && d.Class == ClassDefinitionDrift {
			want[d.Object] = true
		}
	}
	for obj, seen := range want {
		if !seen {
			t.Errorf("a changed definition of %s is not reported (drifts %+v)", obj, report.Drifts)
		}
	}
}

// TestManifestRestoreHashes holds the checked-in manifest to the restore's
// form of every index, trigger and constraint of a freshly migrated store: an object a
// restore deparses differently carries that form as restore_hash, and no
// other object carries one. A migration that adds such an object without a
// regenerated manifest fails here, not on the first restored store.
func TestManifestRestoreHashes(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	idx, trg, con, err := restoreForms(ctx, pool)
	if err != nil {
		t.Fatalf("restore forms: %v", err)
	}
	if len(idx) == 0 || len(trg) == 0 || len(con) == 0 {
		t.Fatalf("restore forms: %d index(es), %d trigger(s), %d constraint(s) — the store has objects a restore reads differently (issue #666); the probe found none",
			len(idx), len(trg), len(con))
	}
	m := Embedded()
	var off []string
	for name, spec := range m.Indexes {
		if spec.RestoreHash != idx[name] {
			off = append(off, "index "+name)
		}
	}
	for key, spec := range m.Triggers {
		if spec.RestoreHash != trg[key] {
			off = append(off, "trigger "+key)
		}
	}
	for key, spec := range m.Constraints {
		if spec.RestoreHash != con[key] {
			off = append(off, "constraint "+key)
		}
	}
	if len(off) > 0 {
		t.Errorf("manifest restore_hash differs from what a restore makes for %s — regenerate manifest.json "+
			"(go test -tags=genmanifest ./internal/schemacontract -run TestGenerateManifest)", strings.Join(off, ", "))
	}
}
