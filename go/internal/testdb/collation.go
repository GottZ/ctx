//go:build integration

package testdb

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// SetupTestDBLinguistic is SetupTestDB on a database whose default collation
// orders text as English does ("alpha" before "Zeta"), as the cluster of the
// production image does (en_US.utf8). The CI image's databases compare by
// bytes (C.UTF-8), so there a statement whose result depends on the
// database's collation gives the same rows as one that names its order. The
// collation is ICU's, which both images carry.
//
// The database is migrated from empty (a locale of its own needs template0),
// one to two seconds a call.
func SetupTestDBLinguistic(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ensureShared(t)
	pool, _ := newDatabase(t, "template0 LOCALE_PROVIDER icu ICU_LOCALE 'en-US'", "", -1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := prepareDatabase(ctx, pool, -1); err != nil {
		t.Fatalf("testdb: prepare the database of the linguistic collation: %v", err)
	}
	var linguistic bool
	if err := pool.QueryRow(ctx, `SELECT 'alpha' < 'Zeta'`).Scan(&linguistic); err != nil || !linguistic {
		t.Fatalf("testdb: the database orders by bytes (err %v); a test on it shows nothing", err)
	}
	return pool
}
