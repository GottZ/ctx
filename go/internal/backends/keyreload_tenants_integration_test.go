//go:build integration

// Review of #807: the reload one tenant's refusal starts looks for the keys of
// every row. A lookup that gets no answer at that moment must not cost
// another tenant's row its key. From the sealed secrets to the wire, as
// keyreload_integration_test.go.
//
//	go test -tags=integration ./internal/backends/ -run TestOneTenantsKeyReload -count=1 -v
package backends_test

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestOneTenantsKeyReloadLeavesAnothersKey(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv(sealbox.EnvKey, hex.EncodeToString([]byte(strings.Repeat("m", 32))))
	t.Setenv(sealbox.EnvKeyPrev, "")
	db := testdb.SetupTestDB(t)
	ctx := context.Background()
	box, err := sealbox.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	// A tenant's row does not dial a loopback address (egress guard), so the
	// tenants' rows stop at the key the attempt would carry; the operator's
	// row goes to the wire.
	op := newKeyedServer(t, "op", "key of _global")
	for scope, url := range map[string]string{"tenant-a": "https://a.example.com", "tenant-b": "https://b.example.com", store.GlobalScope: op.srv.URL} {
		nonce, ct, err := box.Seal("model-key", scope, []byte("key of "+scope))
		if err != nil {
			t.Fatal(err)
		}
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.PutSecret(ctx, tx, "model-key", scope, nonce, ct, 1, nil); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO context_backends (name, base_url, protocol, provider_class, scope, trust, locality, roles, model_map, api_key_ref)
			VALUES ('row of ' || $1::text, $2, 'openai', 'generic', $1::text, 'full-trust', $3, '{dream}', '{"default":"m"}', 'model-key')`,
			scope, url, map[bool]string{true: "lan", false: "external"}[scope == store.GlobalScope]); err != nil {
			t.Fatal(err)
		}
	}

	// The production resolver behind a lookup that gets no answer for the
	// scopes in silent, once each.
	var mu sync.Mutex
	silent := map[string]bool{"tenant-a": true}
	resolve := settings.BackendSecretResolver(db)
	p := backends.NewPool(db, func(ctx context.Context, name, scope, host string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if silent[scope] {
			delete(silent, scope)
			return "", errors.New("secrets: load sealed row: a passing error")
		}
		return resolve(ctx, name, scope, host)
	})
	rowOf := func(scope string) backends.Backend {
		t.Helper()
		chain, err := p.Chain(backends.RoleDream, backends.SensPublic, scope)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range chain {
			if b.Scope == scope {
				return b
			}
		}
		t.Fatalf("no row of %s in its chain", scope)
		return backends.Backend{}
	}
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	operatorCall := func() error {
		chain, err := p.Chain(backends.RoleDream, backends.SensPublic, "")
		if err != nil {
			return err
		}
		_, _, _, err = llm.ChatChain(ctx, chain, backends.RoleDream, "s", "u", llm.Options{}, "",
			10*time.Second, llm.PoolReporter(p), llm.Admission{Admitter: d, Class: dispatch.ClassBackground})
		return err
	}

	if err := p.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	a := rowOf("tenant-a")
	if !a.KeyUnresolved() || rowOf("tenant-b").APIKey != "key of tenant-b" {
		t.Fatalf("fixture: tenant-a lacks its key %t, tenant-b has its own %t", a.KeyUnresolved(), rowOf("tenant-b").APIKey != "")
	}
	if err := operatorCall(); err != nil {
		t.Fatalf("fixture: the operator's row before: %v", err)
	}

	// Tenant A's row is refused: the reload brings A's key, and the lookups for
	// tenant B and for the operator's row get no answer.
	mu.Lock()
	silent["tenant-b"], silent[store.GlobalScope] = true, true
	mu.Unlock()
	p.ReportFailure(a.ID, a.Classify(&httpx.StatusError{Code: http.StatusUnauthorized}), 0)
	for end := time.Now().Add(20 * time.Second); func() bool { b := rowOf("tenant-a"); return b.KeyUnresolved() }(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("tenant-a's row lacks its key 20 s after its refusal")
		}
	}
	mu.Lock()
	asked := len(silent) == 0
	mu.Unlock()
	if !asked {
		t.Fatal("fixture: the reload did not look for the other rows' keys")
	}

	if got := rowOf("tenant-b").APIKey; got != "key of tenant-b" {
		t.Errorf("tenant-b's row after tenant-a's reload: its key %t, want the one it had", got != "")
	}
	if err := operatorCall(); err != nil {
		t.Errorf("the operator's row after tenant-a's reload: %v, want it served", err)
	}
	if n := op.refused.Load(); n != 0 {
		t.Errorf("the operator's backend refused %d calls, want none", n)
	}
	for _, s := range p.Status() {
		if s.EffectiveState != "active" || s.ConsecutiveFails != 0 || len(s.Hints) != 0 {
			t.Errorf("status %+v, want every row active with its key", s)
		}
	}
}
