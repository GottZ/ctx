// The level a request names for its question (`sensitivity` on POST /api/query
// and on POST /api/chat/stream) replaces the tenant's
// pool.default_query_sensitivity, up or down, and never goes below the key's
// _global value. question_level_integration_test.go has the stages behind the
// search and the web chat.
//
//	go test -short ./internal/handler/ -run TestQuestionLevel -count=1 -v
package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
)

// qlConfig is a request's configuration built from the _global row and the
// tenant's row on pool.default_query_sensitivity ("" for no row), as the
// settings build them.
func qlConfig(t *testing.T, global, tenant string) *config.Config {
	t.Helper()
	var rows []config.Override
	if global != "" {
		rows = append(rows, config.Override{Key: defaultQuerySensKey, Value: global})
	}
	if tenant != "" {
		rows = append(rows, config.Override{Key: defaultQuerySensKey, Value: tenant, Source: config.SourceTenant, Raise: true})
	}
	built, issues := config.Build(rows, nil)
	if config.HasErrors(issues) {
		t.Fatalf("config: %v", issues)
	}
	cfg := *built
	cfg.Query, cfg.Rerank = snapshotTestConfig().Query, snapshotTestConfig().Rerank
	return &cfg
}

// TestQuestionLevelNeverBelowTheGlobalDefault: every _global value, every row
// of the tenant and every level a request names, for an admin key as for any
// other. The translation and the embedding of the question go to the least
// trusted backend that takes the level.
func TestQuestionLevelNeverBelowTheGlobalDefault(t *testing.T) {
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	bpool, wire := mqsPool(t)
	rank := map[string]int{}
	levels := []string{""}
	for i, tier := range mqsTiers {
		rank[tier.level] = i
		levels = append(levels, tier.level)
	}
	for _, global := range levels {
		for _, tenant := range levels {
			st := &countingStore{}
			st.cfg.Store(qlConfig(t, global, tenant))
			h := NewQueryHandler(brokenPool(t), st, bpool, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
			for _, named := range levels {
				for _, admin := range []bool{false, true} {
					t.Run(fmt.Sprintf("global_%s/tenant_%s/named_%s/admin_%v", global, tenant, named, admin), func(t *testing.T) {
						bound := 2 // personal, the default of the key
						if global != "" {
							bound = rank[global]
						}
						want := max(bound, rank[tenant]) // rank[""] is 0
						if named != "" {
							want = max(bound, rank[named])
						}
						req := authedQueryRequest(fmt.Sprintf(`{"query":"wie ist der status der datenbank","synthesize":false,"sensitivity":%q}`, named))
						ar := *AuthResultFromContext(req.Context())
						ar.IsAdmin = admin
						wire.take()
						h.HandleQuery(httptest.NewRecorder(), req.WithContext(context.WithValue(req.Context(), authResultKey, &ar)))
						trust := string(mqsTiers[want].trust)
						if got, want := strings.Join(wire.take(), ", "), trust+" /api/chat, "+trust+" /api/embed"; got != want {
							t.Errorf("the question went to %q, want %q", got, want)
						}
					})
				}
			}
		}
	}
}

// TestQuestionLevelBesideARefusedRow: a _global row that does not take effect
// is no known bound, so a question counts as credentials whatever its request
// names. A tenant row that does not leaves the _global value known: a request
// that names a level keeps it, down to that value.
func TestQuestionLevelBesideARefusedRow(t *testing.T) {
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	bpool, wire := mqsPool(t)
	global := func(v string) config.Override { return config.Override{Key: defaultQuerySensKey, Value: v} }
	tenant := config.Override{Key: defaultQuerySensKey, Source: config.SourceTenant, Raise: true, Refused: true}
	for _, c := range []struct {
		name  string
		rows  []config.Override
		named string
		want  backends.Trust
	}{
		{"global_unknown_level", []config.Override{global("bogus")}, "public", backends.TrustFull},
		{"global_empty", []config.Override{global("")}, "internal", backends.TrustFull},
		{"global_refused_beside_a_tenant_row", []config.Override{global("bogus"), {Key: defaultQuerySensKey, Value: "public", Raise: true}}, "public", backends.TrustFull},
		{"tenant_refused_named_below_the_global_value", []config.Override{global("internal"), tenant}, "public", backends.TrustNonPersonal},
		{"tenant_refused_named_above_it", []config.Override{global("internal"), tenant}, "personal", backends.TrustNoCredentials},
		{"tenant_refused_nothing_named", []config.Override{global("internal"), tenant}, "", backends.TrustFull},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, _ := config.Build(c.rows, nil)
			h := NewQueryHandler(brokenPool(t), config.NewStore(cfg), bpool, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
			wire.take()
			h.HandleQuery(httptest.NewRecorder(), authedQueryRequest(fmt.Sprintf(`{"query":"alpha bravo","synthesize":false,"sensitivity":%q}`, c.named)))
			if got, want := strings.Join(wire.take(), ", "), string(c.want)+" /api/embed"; got != want {
				t.Errorf("the question went to %q, want %q", got, want)
			}
		})
	}
}

// TestQuestionLevelUnknownValueIsRefused: a value that is no level is an error
// of the request, not the bound.
func TestQuestionLevelUnknownValueIsRefused(t *testing.T) {
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	bpool, wire := mqsPool(t)
	h := NewQueryHandler(brokenPool(t), config.NewStore(qlConfig(t, "credentials", "")), bpool, nil, blocktype.NewRegistry(), snapshotTestAdmitter(t))
	rec := httptest.NewRecorder()
	h.HandleQuery(rec, authedQueryRequest(`{"query":"alpha bravo","sensitivity":"secret"}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid sensitivity") || len(wire.take()) != 0 {
		t.Errorf("status %d, body %s; want 400 Invalid sensitivity and no call", rec.Code, rec.Body.String())
	}
}
