//go:build integration

// Migration 202: a type write that names a guard threshold stamps the row with
// the serving embedding model (metadata.embed_model), on both transports of
// create and update; a write that leaves the thresholds out keeps the stamp,
// so a damping change after a cutover does not carry the thresholds of one
// model over to the next. The registry serves the stamp as
// GuardPolicy.ThresholdsModel.
//
//	go test -tags=integration ./internal/handler/ -run TestTypeWritesStampTheServingModel -count=1 -v
package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
)

func stampServe(t *testing.T, pool *pgxpool.Pool, model string) {
	t.Helper()
	ctx := context.Background()
	if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
		ModelKey: model, Family: "test", NativeDims: 1024, StoredDims: 1024}, nil); err != nil && !errors.Is(err, embedmigration.ErrModelAlreadyRegistered) {
		t.Fatalf("register %s: %v", model, err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := embedmigration.SwitchServing(ctx, tx, model); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func stampOf(t *testing.T, pool *pgxpool.Pool, reg *blocktype.Registry, name string) (row, served string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		`SELECT COALESCE(metadata->>'embed_model', '') FROM context_block_types WHERE name = $1 AND scope = '_global'`, name).Scan(&row); err != nil {
		t.Fatalf("read stamp of %s: %v", name, err)
	}
	p, ok := reg.Snapshot().Resolve(name)
	if !ok {
		t.Fatalf("%s unresolved", name)
	}
	return row, p.Guard.ThresholdsModel
}

func TestTypeWritesStampTheServingModel(t *testing.T) {
	pool, reg, serverAdmin, _ := t565Fixture(t)
	mh := NewManageHandler(pool, nil, nil, nil, nil, nil, nil, reg)
	creates := []struct {
		label string
		send  func(t *testing.T, name, cfg string) *httptest.ResponseRecorder
	}{
		{"manage type-create", func(t *testing.T, name, cfg string) *httptest.ResponseRecorder {
			t.Helper()
			body := fmt.Sprintf(`{"action":"type-create","data":{"name":%q,"config":%s}}`, name, cfg)
			req := httptest.NewRequest(http.MethodPost, "/api/manage", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(context.WithValue(req.Context(), authResultKey, serverAdmin))
			rec := httptest.NewRecorder()
			mh.HandleManage(rec, req)
			return rec
		}},
		{"PUT /api/types (create)", func(t *testing.T, name, cfg string) *httptest.ResponseRecorder {
			t.Helper()
			return c24TypesReq(t, pool, reg, serverAdmin, http.MethodPut, "/api/types/"+name, `{"config":`+cfg+`}`)
		}},
	}
	updates := t565Transports(pool, reg)
	ok := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d (%s)", rec.Code, rec.Body.String())
		}
	}
	want := func(t *testing.T, name, stamp string) {
		t.Helper()
		if row, served := stampOf(t, pool, reg, name); row != stamp || served != stamp {
			t.Errorf("%s: stamp %q, registry %q; want %q", name, row, served, stamp)
		}
	}

	for i, cr := range creates {
		name := fmt.Sprintf("stamp-%d", i)
		t.Run(cr.label, func(t *testing.T) {
			stampServe(t, pool, "stamp-eight")
			ok(t, cr.send(t, name, `{"v":1,"guard":{"threshold_duplicate":0.985}}`))
			want(t, name, "stamp-eight")
			stampServe(t, pool, "stamp-next")
			for _, up := range updates {
				// A damping change under the next model keeps the stamp:
				// the thresholds stay bound to the model they were set under.
				ok(t, up.send(t, serverAdmin, name, `{"v":1,"retrieval":{"policy":"damped","damping_factor":0.5}}`))
				want(t, name, "stamp-eight")
			}
			for _, up := range updates {
				stampServe(t, pool, "stamp-eight")
				ok(t, up.send(t, serverAdmin, name, `{"v":1,"guard":{"threshold_review":0.95}}`))
				want(t, name, "stamp-eight")
				stampServe(t, pool, "stamp-next")
				// Naming a threshold, also with the value it has, binds the
				// row to the model serving now.
				ok(t, up.send(t, serverAdmin, name, `{"v":1,"guard":{"threshold_review":0.95}}`))
				want(t, name, "stamp-next")
			}
		})
	}
	t.Run("a create without thresholds carries no stamp", func(t *testing.T) {
		for i, cr := range creates {
			name := fmt.Sprintf("stamp-none-%d", i)
			ok(t, cr.send(t, name, `{"v":1,"retrieval":{"policy":"damped","damping_factor":0.5}}`))
			want(t, name, "")
		}
	})
}
