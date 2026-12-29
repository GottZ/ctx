//go:build integration

package overview

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/testdb"
)

// TestFallbackLabelOrdersByBytes (#525): of tags and of categories with
// the same count, the fallback label takes the first three by their bytes and
// lists them in that order, whatever collation the database has. The root map
// prints the label, so in the database's collation the same blocks were named
// differently on the production image and on the CI image.
func TestFallbackLabelOrdersByBytes(t *testing.T) {
	pool := testdb.SetupTestDBLinguistic(t)
	ctx := context.Background()
	const retention = 45 * 24 * time.Hour

	tagged := w3Blocks(t, pool, "tagbytes", 20000, 3)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET tags = ARRAY['alpha','Zeta','beta','Ypsilon'], sensitivity = 'internal'
		WHERE id = ANY($1::uuid[])`, tagged); err != nil {
		t.Fatal(err)
	}
	w3Run(t, pool, "tagbytes", retention, w3Group{members: tagged})
	if got, want := w5LabelOf(t, pool, "tagbytes", tagged[0]).label, "Ypsilon · Zeta · alpha"; got != want {
		t.Errorf("label of the tags alpha, Zeta, beta, Ypsilon: %q, want %q", got, want)
	}

	filed := w3Blocks(t, pool, "catbytes", 20100, 4)
	for i, c := range []string{"alpha", "Zeta", "beta", "Ypsilon"} {
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET category = $2 WHERE id = $1::uuid`, filed[i], c); err != nil {
			t.Fatal(err)
		}
	}
	w3Run(t, pool, "catbytes", retention, w3Group{members: filed})
	if got, want := w5LabelOf(t, pool, "catbytes", filed[0]).label, "Ypsilon · Zeta · alpha"; got != want {
		t.Errorf("label of the categories alpha, Zeta, beta, Ypsilon: %q, want %q", got, want)
	}
}
