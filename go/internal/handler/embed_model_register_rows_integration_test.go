//go:build integration

// PR #638 review (CodeRabbit, register.go): register and query-prefix judge
// "served under an embed role" by the backend rows in the database, read in
// the write's transaction under a lock that holds backend writes and
// cutovers off until it commits. They used to judge by this instance's pool
// snapshot: a row another instance had just enabled, its NOTIFY not seen
// yet, let prefixes onto a model that already stored vectors under the
// built-in pair.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedModelRegisterReadsTheRows -count=1 -v
package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedModelRegisterReadsTheRows(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool) // its pool snapshot is never reloaded here: the other instance's write is unseen
	seedRow := func(name, model string) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := store.CreateBackend(ctx, tx, &backends.Backend{
			Name: name, Host: "http://10.0.0.7:8081", Protocol: backends.ProtocolOpenAI,
			ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull, Locality: backends.LocalityLAN,
			Roles: []string{backends.RoleEmbed}, ModelMap: map[string]backends.ModelSpec{"default": {Model: model}},
			Enabled: true, Scope: backends.GlobalScope,
		}, nil); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}

	seedRow("serves-reg", "reg-served")
	rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-register", "data": map[string]any{
		"model_key": "reg-served", "family": "f", "native_dims": 1024, "stored_dims": 1024, "document_prefix": ""}})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("prefixes for a model a row serves (unseen by the snapshot) = %d %s, want 400", rec.Code, rec.Body.String())
	}

	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-register", "data": map[string]any{
		"model_key": "qp-served", "family": "f", "native_dims": 1024, "stored_dims": 1024}}))
	seedRow("serves-qp", "qp-served")
	rec = manageAdmin(t, h, map[string]any{"action": "embed-migration-query-prefix", "data": map[string]any{
		"model_key": "qp-served", "query_prefix": "Q: "}})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("query prefix of a model a row serves (unseen by the snapshot) = %d %s, want 400", rec.Code, rec.Body.String())
	}
}
