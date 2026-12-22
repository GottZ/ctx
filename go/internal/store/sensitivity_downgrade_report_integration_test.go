//go:build integration

package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestADowngradeIsReportedOnceItCommitted (second review of #554): a confirmed
// downgrade is decided under the row's lock and reported (the WARN line of the
// surfaces) once its transaction has committed. An update or a block batch
// whose COMMIT fails lowered nothing and reports nothing; a report at the
// decision survived the tests.
func TestADowngradeIsReportedOnceItCommitted(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, stmt := range []string{
		`CREATE FUNCTION zz_refuse_downgrade() RETURNS trigger LANGUAGE plpgsql AS $$
		 BEGIN IF NEW.title LIKE 'refused%' THEN RAISE EXCEPTION 'refused at commit'; END IF; RETURN NULL; END $$`,
		`CREATE CONSTRAINT TRIGGER zz_refuse_downgrade AFTER UPDATE ON context_blocks
		 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION zz_refuse_downgrade()`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	scopes := []string{"downgrade"}
	writes := map[string]func(id string, d store.UpdateBlockData) error{
		"update": func(id string, d store.UpdateBlockData) error {
			_, _, err := store.UpdateBlock(ctx, pool, id, d, scopes)
			return err
		},
		"batch": func(id string, d store.UpdateBlockData) error {
			_, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{ubuUpdate(id, d, scopes...)}, "downgrade", nil, nil)
			return err
		},
	}
	for name, write := range writes {
		for _, refused := range []bool{false, true} {
			title := name
			if refused {
				title = "refused " + name
			}
			b, err := store.UpsertBlock(ctx, pool, "batch", title, "personal text", nil, nil, "downgrade", true,
				store.SensitivityWrite{Value: backends.SensPersonal, Manual: true}, "")
			if err != nil {
				t.Fatal(err)
			}
			var reports []string
			err = write(b.ID, store.UpdateBlockData{Sensitivity: ubuPtr(string(backends.SensPublic)), ConfirmSensitivityDowngrade: true,
				SensitivityDowngraded: func(from, to backends.Sensitivity) { reports = append(reports, string(from)+" to "+string(to)) }})
			if refused != (err != nil && strings.Contains(err.Error(), "refused at commit")) {
				t.Fatalf("%s: %v, want a refusal at the commit: %v", title, err, refused)
			}
			want := "personal to public"
			if refused {
				want = ""
			}
			if got := strings.Join(reports, ", "); got != want {
				t.Errorf("%s: reported %q, want %q", title, got, want)
			}
		}
	}
}
