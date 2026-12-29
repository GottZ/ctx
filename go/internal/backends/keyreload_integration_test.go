//go:build integration

// Issue #785, from the sealed secret to the wire: the secret lookup of a
// reload meets a passing database error (the secret table is out of reach),
// the row stays in the pool without its key, and its backend answers 401. The
// 401 starts one reload, through the production resolver, and the calls after
// it carry the key. No NOTIFY listener runs here: nothing else reloads.
//
//	go test -tags=integration ./internal/backends/ -run TestAKeyThatDidNotResolve -count=1 -v
package backends_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// keyedServer is a model server that answers calls with the bearer key only
// (want "" takes every call) and counts the refusals.
type keyedServer struct {
	want    atomic.Pointer[string]
	refused atomic.Int64
	srv     *httptest.Server
}

func newKeyedServer(t *testing.T, name, want string) *keyedServer {
	t.Helper()
	s := &keyedServer{}
	s.want.Store(&want)
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if k := *s.want.Load(); k != "" && r.Header.Get("Authorization") != "Bearer "+k {
			s.refused.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"error":{"message":"no key","code":"invalid_api_key"}}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			vec := make([]float32, 4096)
			vec[0] = 1
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"index": 0, "embedding": vec}}})
			return
		}
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}],"usage":{"completion_tokens":1,"prompt_tokens":1}}`, name)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func TestAKeyThatDidNotResolveComesBackWithARefusal(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv(sealbox.EnvKey, hex.EncodeToString([]byte(strings.Repeat("m", 32))))
	t.Setenv(sealbox.EnvKeyPrev, "")
	db := testdb.SetupTestDB(t)
	ctx := context.Background()
	const key = "sk-the-key"
	box, err := sealbox.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	nonce, ct, err := box.Seal("cloud-key", store.GlobalScope, []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutSecret(ctx, tx, "cloud-key", store.GlobalScope, nonce, ct, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	cloud, local := newKeyedServer(t, "cloud", key), newKeyedServer(t, "local", "")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	const row = `INSERT INTO context_backends (name, base_url, protocol, provider_class, scope, trust, locality, roles, model_map, priority, api_key_ref)
		VALUES ($1, $2, 'openai', 'generic', '_global', 'full-trust', 'lan', '{dream,embed}', '{"default":"m"}', $3, $4)`
	exec(row, "cloud", cloud.srv.URL, 90, "cloud-key")
	exec(row, "local", local.srv.URL, 10, nil)

	// One keyed row: a lookup per reload.
	var lookups atomic.Int64
	resolve := settings.BackendSecretResolver(db)
	p := backends.NewPool(db, func(ctx context.Context, name, scope, host string) (string, error) {
		lookups.Add(1)
		return resolve(ctx, name, scope, host)
	})
	status := func() backends.BackendStatus {
		t.Helper()
		for _, s := range p.Status() {
			if s.Name == "cloud" {
				return s
			}
		}
		t.Fatal("no row cloud")
		return backends.BackendStatus{}
	}
	// keyless leaves the row without its key: a reload while the secret table
	// is out of reach, for the length of this one reload.
	keyless := func() {
		t.Helper()
		exec(`ALTER TABLE context_secrets RENAME TO context_secrets_away`)
		if err := p.Reload(ctx); err != nil {
			t.Fatalf("reload: %v, want nil: the row stays without its key", err)
		}
		exec(`ALTER TABLE context_secrets_away RENAME TO context_secrets`)
		if b := p.Snapshot(); len(b) != 2 || !b[0].KeyUnresolved() || b[0].KeyAbsent {
			t.Fatalf("fixture: %d rows, unresolved %t, absent %t — want the row without its key, and no answer that there is none", len(b), b[0].KeyUnresolved(), b[0].KeyAbsent)
		}
	}
	healed := func() {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if !p.Snapshot()[0].KeyUnresolved() {
				return
			}
		}
		t.Fatal("the row still stands without its key 20 s after its 401: nothing reloaded the pool")
	}

	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	chat := func() (string, error) {
		chain, err := p.Chain(backends.RoleDream, backends.SensPublic, "")
		if err != nil {
			return "", err
		}
		_, served, _, err := llm.ChatChain(ctx, chain, backends.RoleDream, "s", "u", llm.Options{}, "",
			10*time.Second, llm.PoolReporter(p), llm.Admission{Admitter: d, Class: dispatch.ClassBackground})
		if err != nil {
			return "", err
		}
		return served.Name, nil
	}
	embedOne := func(text string) (string, error) {
		chain, err := p.Chain(backends.RoleEmbed, backends.SensPublic, "")
		if err != nil {
			return "", err
		}
		_, served, _, _, err := embedcache.EmbedChain(ctx, db, chain, backends.RoleEmbed, text, embed.PrefixQuery,
			embedcache.ReportFunc(llm.PoolReporter(p)), embedcache.Admission{Admitter: d, Class: dispatch.ClassBackground})
		if err != nil {
			return "", err
		}
		return served.Name, nil
	}

	walks := []struct {
		name string
		call func() (string, error)
	}{
		{"the chat walk", chat},
		{"the embed walk", func() (string, error) { return embedOne(fmt.Sprint("text ", time.Now().UnixNano())) }},
	}
	for i, w := range walks {
		t.Run(w.name, func(t *testing.T) {
			keyless()
			before, reloads := lookups.Load(), status().KeyReloads
			// The burst: every call goes on to the local row, none waits.
			var wg sync.WaitGroup
			for range 12 {
				wg.Go(func() {
					if got, err := w.call(); err != nil || (got != "local" && got != "cloud") {
						t.Errorf("a call of the burst: served by %q, %v", got, err)
					}
				})
			}
			wg.Wait()
			healed()
			if got, err := w.call(); err != nil || got != "cloud" {
				t.Fatalf("the call after the reload: served by %q, %v — want cloud, with its key and out of its cooldown", got, err)
			}
			if n := lookups.Load() - before; n != 1 {
				t.Errorf("%d reloads for a burst of refusals, want 1", n)
			}
			if st := status(); st.KeyReloads != reloads+1 || st.ConsecutiveFails != 0 || st.EffectiveState != "active" {
				t.Errorf("walk %d: status %+v, want one more reload and no failure", i, st)
			}
		})
	}

	t.Run("a deleted secret is an answer", func(t *testing.T) {
		exec(`DELETE FROM context_secrets WHERE name = 'cloud-key'`)
		if err := p.Reload(ctx); err != nil {
			t.Fatal(err)
		}
		if b := p.Snapshot()[0]; !b.KeyUnresolved() || !b.KeyAbsent {
			t.Errorf("unresolved %t, absent %t, want both", b.KeyUnresolved(), b.KeyAbsent)
		}
		exec(`INSERT INTO context_secrets (name, scope, ciphertext, nonce, key_version) VALUES ('cloud-key', '_global', $1, $2, 1)`, ct, nonce)
		if err := p.Reload(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a key the backend refuses starts no reload", func(t *testing.T) {
		rotated := "sk-another"
		cloud.want.Store(&rotated)
		before, refused := lookups.Load(), cloud.refused.Load()
		for range 5 {
			if got, err := chat(); err != nil || got != "local" {
				t.Fatalf("served by %q, %v — want local behind the refused row", got, err)
			}
		}
		time.Sleep(200 * time.Millisecond)
		if cloud.refused.Load() == refused {
			t.Fatal("fixture: the backend refused no call")
		}
		if n := lookups.Load() - before; n != 0 {
			t.Errorf("%d reloads after refusals of a key that did resolve, want 0", n)
		}
		if st := status(); st.LastErrorClass != "auth" {
			t.Errorf("last error %q, want auth", st.LastErrorClass)
		}
	})
}
