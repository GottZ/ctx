//go:build integration

// PR #638 review (CodeRabbit, backends_embed_space.go, CWE-200): the warning
// of the embed space check names a model served with prefixes of its own.
// It looked through every row of the pool snapshot, so the write of one
// tenant's row could name a model only another tenant's private row serves.
// It now looks only at the rows visible to the written row's scope (the
// _global rows and the row's own tenant's: backends.VisibleTo).
//
//	go test -tags=integration ./internal/handler/ -run TestBackendEmbedSpaceWarningKeepsToTheScope -count=1 -v
package handler

import (
	"context"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestBackendEmbedSpaceWarningKeepsToTheScope(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	for _, slug := range []string{"warn-a", "warn-b"} {
		if _, err := pool.Exec(ctx, `INSERT INTO context_tenants (slug, display_name) VALUES ($1::text, $1::text)`, slug); err != nil {
			t.Fatalf("tenant %s: %v", slug, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO context_tenant_scopes (tenant_id, scope) SELECT id, $1::text FROM context_tenants WHERE slug = $1::text`, slug); err != nil {
			t.Fatalf("tenant scope %s: %v", slug, err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims, query_prefix, document_prefix)
		VALUES ('warn-b-private-model', 'x', 1024, 1024, 'Q: ', '')`); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Ends the transaction when the setup fails before the commit: the
	// test database's cleanup closes the pool, which waits for the
	// connection a transaction still holds (PR #638 review). After the
	// commit it is a no-op.
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.CreateBackend(ctx, tx, &backends.Backend{
		Name: "warn-b-embed", Host: "https://embed.example.org", Protocol: backends.ProtocolOpenAI,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull, Locality: backends.LocalityExternal,
		Roles: []string{backends.RoleEmbed}, ModelMap: map[string]backends.ModelSpec{"default": {Model: "warn-b-private-model"}},
		Enabled: true, Scope: "warn-b",
	}, nil); err != nil {
		t.Fatalf("tenant b row: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	row := &backends.Backend{Name: "warn-a-embed", Roles: []string{backends.RoleEmbed}, Enabled: true, Scope: "warn-a",
		ModelMap: map[string]backends.ModelSpec{"default": {Model: "warn-a-unregistered"}}}
	if warn, _ := h.checkEmbedSpace(nil, nil, row); strings.Contains(warn, "warn-b-private-model") {
		t.Errorf("the warning of tenant a's row names tenant b's private model: %s", warn)
	}
	// The same model on a _global row is everyone's and is named.
	if _, err := pool.Exec(ctx, `UPDATE context_backends SET scope = '_global', name = 'warn-global-embed' WHERE name = 'warn-b-embed'`); err != nil {
		t.Fatal(err)
	}
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if warn, _ := h.checkEmbedSpace(nil, nil, row); !strings.Contains(warn, "warn-b-private-model") {
		t.Errorf("the warning does not name a model a _global row serves with prefixes: %q", warn)
	}
}
