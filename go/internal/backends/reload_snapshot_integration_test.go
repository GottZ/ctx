//go:build integration

// PR #638 review (CodeRabbit, pool.go): a reload reads the backend rows, the
// disable profiles and the embedding model register in one database
// snapshot (a repeatable-read, read-only transaction). Read one after the
// other, a write committed between them — a cutover with a prefix change of
// the model it leaves — gave a snapshot whose model/prefix pair never
// existed together in the database.
//
//	go test -tags=integration ./internal/backends/ -run TestReloadReadsOneDatabaseSnapshot -count=1 -v
package backends_test

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestReloadReadsOneDatabaseSnapshot(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	if _, err := pool.Exec(ctx, `INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims, query_prefix)
		VALUES ('snap-model', 'x', 1024, 1024, 'before: ')`); err != nil {
		t.Fatal(err)
	}
	p := backends.NewPool(pool, nil)
	defer backends.SetReloadAfterRowsHookForTest(nil)
	backends.SetReloadAfterRowsHookForTest(func() {
		if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET query_prefix = 'after: ' WHERE model_key = 'snap-model'`); err != nil {
			t.Errorf("write between the reads: %v", err)
		}
	})
	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	prof, ok := p.EmbedProfiles()["snap-model"]
	if !ok || prof.QueryPrefix == nil || *prof.QueryPrefix != "before: " {
		t.Errorf("register row in the snapshot = %+v (ok %v), want the state the rows were read in (\"before: \")", prof, ok)
	}
}
