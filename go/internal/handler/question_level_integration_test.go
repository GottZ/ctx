//go:build integration

// The level a request names for its question, at every place that sends the
// question somewhere (question_level_test.go has every combination of the rows
// and the request up to the search): translation, temporal check, embedding,
// rerank (the cross-encoder, and the LLM judge where no backend has the rerank
// role) and synthesis of POST /api/query, and the chat call of POST
// /api/chat/stream. The _global row and the tenant's row on
// pool.default_query_sensitivity are rows of context_settings, read by the
// production overlay.
//
//	go test -tags=integration ./internal/handler/ -run TestQuestionLevel -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// qlSetDefault writes the row on pool.default_query_sensitivity at scope.
func qlSetDefault(t *testing.T, pool *pgxpool.Pool, scope string, level backends.Sensitivity) {
	t.Helper()
	ctx := context.Background()
	raw, _ := json.Marshal(level)
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return store.UpsertSetting(ctx, tx, defaultQuerySensKey, scope, raw, nil)
	}); err != nil {
		t.Fatalf("default level %s at %s: %v", level, scope, err)
	}
}

// qlNamedPublic is cfg for a request that names public. The _global value is
// public, so the request is held at the level it names; the default of the
// key's tenant is credentials, so a step that takes the default in place of the
// request's level does not run at public.
func qlNamedPublic(t *testing.T, cfg *config.Config) *config.Config {
	t.Helper()
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password") // the build requires it
	next := qlConfig(t, string(backends.SensPublic), string(backends.SensCredentials))
	level := next.Pool.DefaultQuerySensitivity
	from, to := reflect.ValueOf(cfg).Elem(), reflect.ValueOf(next).Elem()
	for i := range to.NumField() {
		if to.Type().Field(i).IsExported() {
			to.Field(i).Set(from.Field(i))
		}
	}
	next.Pool.DefaultQuerySensitivity = level
	return next
}

// qlStore is a configuration store over the rows, as boot builds it, each
// generation with the parts tune sets.
func qlStore(t *testing.T, pool *pgxpool.Pool, tune func(*config.Config)) *config.Store {
	t.Helper()
	envCfg, _ := config.FromEnv()
	cs := config.NewStore(envCfg)
	if err := settings.Reload(context.Background(), pool, cs); err != nil {
		t.Fatalf("reload: %v", err)
	}
	tuned := func(c *config.Config) *config.Config {
		next := *c
		tune(&next)
		return &next
	}
	overlay := settings.TenantOverlay(pool)
	cs = config.NewStore(tuned(cs.Snapshot()))
	cs.SetOverlay(func(ctx context.Context, base *config.Config, scope string) (*config.Config, error) {
		c, err := overlay(ctx, base, scope)
		if err != nil {
			return nil, err
		}
		return tuned(c), nil
	})
	return cs
}

func qlSetup(t *testing.T) {
	t.Helper()
	for _, v := range config.EnvVars() {
		t.Setenv(v, "")
	}
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	t.Setenv(settings.EnvDisable, "")
	config.SetRequestScopeHook(RequestTenantScope)
	t.Cleanup(func() { config.SetRequestScopeHook(nil) })
}

// qlChatModel is a chat backend that counts its calls and answers each.
func qlChatModel(t *testing.T) *chatLLM {
	t.Helper()
	c := &chatLLM{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c.mu.Lock()
		c.bodies = append(c.bodies, "")
		c.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(c.srv.Close)
	return c
}

// TestQuestionLevelReachesEveryStage: every pair of a _global value and a level
// the request names, below a tenant's default of credentials. Every model call
// of the query, on the wire and in the model-call log, is made at the higher of
// the pair; the blocks are public.
func TestQuestionLevelReachesEveryStage(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	qlSetup(t)
	s := newQuestionStages(t)
	qlSetDefault(t, s.pool, titleFloorScope, backends.SensCredentials)
	keyCtx := context.WithValue(context.Background(), authResultKey, &auth.AuthResult{HomeScope: titleFloorScope, ReadScopes: []string{titleFloorScope}, IsValid: true})
	for g, global := range mqsTiers {
		qlSetDefault(t, s.pool, store.GlobalScope, backends.Sensitivity(global.level))
		cs := qlStore(t, s.pool, func(c *config.Config) {
			tuned := stagesConfig()
			c.Query, c.Rerank, c.Graph, c.EmbedBackfill = tuned.Query, tuned.Rerank, tuned.Graph, tuned.EmbedBackfill
		})
		if p := cs.SnapshotForRequest(keyCtx).Pool; p.DefaultQuerySensitivity != backends.SensCredentials {
			t.Fatalf("premise: the tenant's default is %s, want credentials", p.DefaultQuerySensitivity)
		}
		for n, named := range mqsTiers {
			for _, judge := range []bool{false, true} {
				t.Run(fmt.Sprintf("global_%s/named_%s/judge_%v", global.level, named.level, judge), func(t *testing.T) {
					want := mqsTiers[max(g, n)].level
					s.check(t, cs, judge, want, want, func(h *QueryHandler, text string) string {
						raw, _ := json.Marshal(map[string]any{"query": text, "sensitivity": named.level})
						w := httptest.NewRecorder()
						h.HandleQuery(w, httptest.NewRequest(http.MethodPost, "/api/query", strings.NewReader(string(raw))).WithContext(keyCtx))
						return w.Body.String()
					})
				})
			}
		}
	}
}

// TestQuestionLevelOfAChatTurn: POST /api/chat/stream, every pair of a _global
// value and a level the request names (or none), below a tenant's default of
// credentials, for an admin key as for any other. The turn goes to the least
// trusted chat backend that takes the level, and the message is stored at it.
func TestQuestionLevelOfAChatTurn(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	qlSetup(t)
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	const home = "private"
	qlSetDefault(t, pool, home, backends.SensCredentials)
	member := (&tfrFixture{pool: pool}).key(t, "ql-member", home, nil, store.DefaultTenantID, auth.RoleMember)
	admin := *member
	admin.IsAdmin = true

	models := make([]*chatLLM, len(mqsTiers))
	rows := make([]backends.Backend, len(mqsTiers))
	for i, tier := range mqsTiers {
		models[i] = qlChatModel(t)
		rows[i] = wcsRow(tier.level, models[i], tier.trust, len(mqsTiers)-i)
	}
	bpool := backends.NewPool(nil, nil)
	bpool.SeedSnapshotForTest(rows)
	for g, global := range mqsTiers {
		qlSetDefault(t, pool, store.GlobalScope, backends.Sensitivity(global.level))
		h := NewChatHandler(pool, qlStore(t, pool, func(*config.Config) {}), bpool, nil, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
		for n := -1; n < len(mqsTiers); n++ {
			body, want := map[string]any{"message": "hello", "tools_enabled": false}, 3 // the tenant's default
			name := "none"
			if n >= 0 {
				name = mqsTiers[n].level
				body["sensitivity"], want = name, max(g, n)
			}
			for _, ar := range []*auth.AuthResult{member, &admin} {
				t.Run(fmt.Sprintf("global_%s/named_%s/admin_%v", global.level, name, ar.IsAdmin), func(t *testing.T) {
					before := make([]int, len(models))
					for i, m := range models {
						before[i] = m.calls()
					}
					raw, _ := json.Marshal(body)
					w := httptest.NewRecorder()
					h.HandleStream(w, httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(string(raw))).
						WithContext(context.WithValue(ctx, authResultKey, ar)))
					sess := wcsEvents(t, w.Body.String(), "session")
					if w.Code != http.StatusOK || len(sess) != 1 || len(wcsEvents(t, w.Body.String(), "done")) != 1 {
						t.Fatalf("premise: the turn did not end: %d %s", w.Code, w.Body.String())
					}
					for i, m := range models {
						if got, called := m.calls()-before[i], i == want; (got == 1) != called || got > 1 {
							t.Errorf("%d calls to the backend for %s, want the one call at %s", got, mqsTiers[i].level, mqsTiers[want].level)
						}
					}
					var stored string
					if err := pool.QueryRow(ctx, `SELECT sensitivity FROM context_chat_messages WHERE session_id = $1 AND role = 'user'`,
						sess[0]["session_id"]).Scan(&stored); err != nil {
						t.Fatal(err)
					}
					if stored != mqsTiers[want].level {
						t.Errorf("the message is stored at %s, want %s", stored, mqsTiers[want].level)
					}
				})
			}
		}
	}
}
