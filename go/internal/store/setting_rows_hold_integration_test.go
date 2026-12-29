//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestHoldSettingRowsOfAKeyThatLostAScope: a write that holds the rows it was
// decided on names the scopes of these rows. A key that lost another scope
// while its request ran writes on (issue #593, point 3), one that lost a scope
// of the write does not.
func TestHoldSettingRowsOfAKeyThatLostAScope(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	key, _, err := store.CreateApiKey(ctx, pool, "hsr", "hsr-home", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		had  store.RequestKey
		want error
	}{
		{"it lost none", store.RequestKey{ID: key.ID, HomeScope: key.HomeScope}, nil},
		{"it lost another scope", store.RequestKey{ID: key.ID, HomeScope: key.HomeScope, AllowedScopes: []string{"hsr-other"}}, nil},
		{"it lost the scope of the write", store.RequestKey{ID: key.ID, HomeScope: "hsr-write"}, store.ErrRequestKeyGone},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		at := key.HomeScope
		if c.want != nil {
			at = c.had.HomeScope
		}
		err = store.HoldSettingRows(store.WithRequestKey(ctx, c.had), tx, "pool.llm_audit_min_sensitivity", []string{store.GlobalScope, at}, nil)
		if !errors.Is(err, c.want) || (c.want == nil) != (err == nil) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
		_ = tx.Rollback(ctx)
	}
}
