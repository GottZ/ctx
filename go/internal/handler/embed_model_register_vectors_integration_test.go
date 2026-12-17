//go:build integration

// PR #638 review (CodeRabbit, embed_model_register.go): register refused
// prefixes only for a model a backend row serves today. A model whose rows
// are gone keeps its stored vectors — made with ctx's built-in document
// prefix while it had no register row — and a register row with another
// document prefix put a second space under the same name: the next row that
// serves the model embeds new blocks under the registered prefix, and the
// backfill leaves the old vectors as they are. Register now looks at the
// vectors stored under the name (serving column, archived blocks too) and
// refuses a document prefix other than the built-in one there; a query
// prefix, the built-in document prefix and a model without stored vectors
// stay registrable.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedModelRegisterLooksAtTheStoredVectors -count=1 -v
package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedModelRegisterLooksAtTheStoredVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)

	// A row served the model, a block stored its vector, the row is gone.
	storedUnder := func(model string, archive bool) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		id, err := store.CreateBackend(ctx, tx, &backends.Backend{
			Name: "serves-" + model, Host: "http://10.0.0.7:8081", Protocol: backends.ProtocolOpenAI,
			ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull, Locality: backends.LocalityLAN,
			Roles: []string{backends.RoleEmbed}, ModelMap: map[string]backends.ModelSpec{"default": {Model: model}},
			Enabled: true, Scope: backends.GlobalScope,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		b, err := store.UpsertBlock(ctx, pool, "learnings", "stored under "+model, "a text embedded with the built-in document prefix", nil, nil, "private", true, store.SensitivityWrite{}, "knowledge")
		if err != nil {
			t.Fatal(err)
		}
		vec := make([]float32, 1024)
		for i := range vec {
			vec[i] = float32(i%5) - 2
		}
		if err := store.StoreEmbedding(ctx, pool, b.ID, model, vec); err != nil {
			t.Fatal(err)
		}
		if archive {
			if _, err := store.DeleteBlock(ctx, pool, b.ID, []string{"private"}); err != nil {
				t.Fatal(err)
			}
		}
		del, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = del.Rollback(ctx) }()
		if _, found, err := store.DeleteBackend(ctx, del, id, nil, nil); err != nil || !found {
			t.Fatalf("delete the row: found=%v %v", found, err)
		}
		if err := del.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	register := func(data map[string]any) (int, string) {
		t.Helper()
		data["family"], data["native_dims"], data["stored_dims"] = "f", 1024, 1024
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-register", "data": data})
		return rec.Code, rec.Body.String()
	}

	storedUnder("gone-m", false)
	if code, body := register(map[string]any{"model_key": "gone-m", "document_prefix": "D: "}); code != http.StatusBadRequest || !strings.Contains(body, "stored vectors") {
		t.Errorf("another document prefix for a model with stored vectors = %d %s, want 400 naming the stored vectors", code, body)
	}
	if code, body := register(map[string]any{"model_key": "gone-m", "query_prefix": "Q: "}); code != http.StatusOK {
		t.Errorf("a query prefix for a model with stored vectors = %d %s, want 200 (stored documents do not depend on it)", code, body)
	}

	storedUnder("archived-m", true)
	if code, body := register(map[string]any{"model_key": "archived-m", "document_prefix": ""}); code != http.StatusBadRequest {
		t.Errorf("no document prefix for a model whose vector sits on an archived block = %d %s, want 400", code, body)
	}

	storedUnder("builtin-m", false)
	if code, body := register(map[string]any{"model_key": "builtin-m", "document_prefix": embed.PrefixDocument.Builtin()}); code != http.StatusOK {
		t.Errorf("the built-in document prefix, spelled out, for a model with stored vectors = %d %s, want 200", code, body)
	}

	if code, body := register(map[string]any{"model_key": "fresh-m", "document_prefix": "", "query_prefix": "Q: "}); code != http.StatusOK {
		t.Errorf("prefixes for a model without stored vectors = %d %s, want 200", code, body)
	}
}

// TestEmbedModelRegisterScansOutsideItsLock: the look at the stored vectors
// runs before the register's transaction (harrier wave 1c review). Inside it,
// it held ACCESS SHARE on context_blocks while the register waited for
// context_backends — the opposite order of the confirm's swap (context_backends
// first, then context_blocks for the RENAME): deadlock (40P01). Between the
// look and the register's lock, a swap's statements run through.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedModelRegisterScansOutsideItsLock -count=1 -v
func TestEmbedModelRegisterScansOutsideItsLock(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	scanned, release := make(chan struct{}), make(chan struct{})
	defer func() { registerAfterScanHook = nil }()
	registerAfterScanHook = func() {
		close(scanned)
		<-release
	}
	code := make(chan int, 1)
	go func() {
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-register", "data": map[string]any{
			"model_key": "scan-m", "family": "f", "native_dims": 1024, "stored_dims": 1024, "document_prefix": "D: "}})
		code <- rec.Code
	}()
	<-scanned
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{`SET LOCAL lock_timeout = '5s'`, `LOCK TABLE context_backends IN SHARE ROW EXCLUSIVE MODE`} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	time.Sleep(200 * time.Millisecond) // the register now waits for context_backends
	if _, err := tx.Exec(ctx, `ALTER TABLE context_blocks RENAME COLUMN embedding TO embedding_old`); err != nil {
		t.Errorf("the swap's RENAME beside a register: %v", err)
	}
	_ = tx.Rollback(ctx)
	if c := <-code; c != http.StatusOK {
		t.Errorf("register = %d, want 200 once the swap ended", c)
	}
}
