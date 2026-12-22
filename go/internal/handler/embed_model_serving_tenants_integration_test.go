//go:build integration

// Issue #706, open question 5: a tenant's embed row writes its tenant's
// blocks with its own model, before a serving model is named and after it. A
// store with such vectors was named by no command, only by the SQL statement
// by hand. With the operator's statement, as on a confirm, they stay: the
// guard compares only the serving model's vectors and leaves those blocks
// waiting.
//
// And issue #651, points 5 and 7, for the naming: another instance's
// environment and an instance of an older release are seen.
//
//	go test -tags=integration ./internal/handler/ -run 'TestEmbedMigrationServing(TenantVectors|SeesTheOtherInstances|WaitsForAStampingWrite)' -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testrefused"
)

// servTenantRow writes an enabled embed row of model for a new tenant that
// owns scopes, homed in the first of them, and returns it.
func servTenantRow(t *testing.T, pool *pgxpool.Pool, model string, scopes ...string) *backends.Backend {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `WITH t AS (INSERT INTO context_tenants (slug, display_name) VALUES (($1::text[])[1], ($1::text[])[1]) RETURNING id)
		INSERT INTO context_tenant_scopes (scope, tenant_id) SELECT s, t.id FROM t, unnest($1::text[]) AS s`, scopes); err != nil {
		t.Fatal(err)
	}
	b := &backends.Backend{Name: "row-of-" + scopes[0], Host: "http://10.0.0.8:8081", Protocol: backends.ProtocolOpenAI,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull, Locality: backends.LocalityLAN,
		Roles: []string{backends.RoleEmbed}, ModelMap: map[string]backends.ModelSpec{"default": {Model: model}},
		Enabled: true, Scope: scopes[0]}
	if _, err := store.CreateBackend(ctx, tx, b, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return b
}

func servNameWithTenants(t *testing.T, h *ManageHandler) *httptest.ResponseRecorder {
	t.Helper()
	return manageAdmin(t, h, map[string]any{"action": "embed-migration-serving",
		"data": map[string]any{"model_key": servModel, "confirm_tenant_embed_rows": true}})
}

func TestEmbedMigrationServingTenantVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	refused := func(t *testing.T, pool *pgxpool.Pool, rec *httptest.ResponseRecorder, want ...string) {
		t.Helper()
		if rec.Code != http.StatusBadRequest || servPointer(t, pool) != "" {
			t.Fatalf("naming = %d %s (pointer %q), want 400 and no pointer", rec.Code, rec.Body.String(), servPointer(t, pool))
		}
		for _, w := range want {
			if !strings.Contains(rec.Body.String(), w) {
				t.Errorf("refusal %s lacks %q", rec.Body.String(), w)
			}
		}
	}
	vector := func(t *testing.T, pool *pgxpool.Pool, row *backends.Backend, title, scope string, axis int) string {
		t.Helper()
		id := servBlock(t, pool, title, scope)
		if err := store.StoreEmbeddingFrom(ctx, pool, id, store.EmbeddingSourceOf(row, backends.RoleEmbed), servOwnVec(axis, -1, 1)); err != nil {
			t.Fatal(err)
		}
		return id
	}

	t.Run("named with the statement, and the guard leaves the tenant's blocks waiting", func(t *testing.T) {
		pool, h := servOwnStore(t)
		row := servTenantRow(t, pool, servOther, "acme", "acme:notes")
		vector(t, pool, row, "in the row's scope", "acme", 50)
		id := vector(t, pool, row, "in the tenant's other scope", "acme:notes", 51)
		if _, err := store.DeleteBlock(ctx, pool, vector(t, pool, row, "archived", "acme:notes", 52), []string{"acme:notes"}); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, servName(t, h, servModel), "tenants' own embed rows wrote vectors of another model", "confirm_tenant_embed_rows",
			`1 vector(s) of \"serv-other\" in acme, written by the tenant's own row, 2 vector(s) of \"serv-other\" in acme:notes, written by the tenant's own row, 1 vector(s) of \"serv-harrier\"`)

		m := mustSuccess(t, servNameWithTenants(t, h))
		if got := toJSON(m["tenant_vectors"]); servPointer(t, pool) != servModel || m["stored_vectors"] != float64(1) ||
			got != `[{"model":"serv-other","scope":"acme","vectors":1},{"model":"serv-other","scope":"acme:notes","vectors":2}]` {
			t.Errorf("naming with the statement = %v (pointer %q), want %s named, one vector of it and the tenant's three counted", m, servPointer(t, pool), servModel)
		}
		servGuardRun(t, pool)
		if s := servGuardOf(t, pool, id); s.status != "active" || s.duplicate != 0 {
			t.Errorf("the tenant's block after a guard batch = %+v, want it unchecked", s)
		}
		set := blocktype.NewRegistry().Snapshot()
		if n, _, err := guard.PendingOtherModel(ctx, pool, []string{"acme", "acme:notes"}, set.GuardCheckTypes()); err != nil || n != 2 {
			t.Errorf("pending_other_model of the tenant = %d (%v), want its 2 live blocks", n, err)
		}
		// The tenant's row goes on writing its blocks with its model.
		vector(t, pool, row, "after the naming", "acme", 53)
	})
	t.Run("the way the refusal names holds, and the other order does not", func(t *testing.T) {
		pool, h := servOwnStore(t)
		row := servTenantRow(t, pool, servOther, "acme")
		vector(t, pool, row, "the tenant's", "acme", 58)
		move := func(from, to string) {
			t.Helper()
			if tag, err := pool.Exec(ctx, `UPDATE context_backends SET model_map = replace(model_map::text, $2, $3)::jsonb WHERE name = $1`, row.Name, from, to); err != nil || tag.RowsAffected() != 1 {
				t.Fatal(tag, err)
			}
		}
		rec := servName(t, h, servModel)
		refused(t, pool, rec, "name it with confirm_tenant_embed_rows if they may stay", "moved to the model only after that")

		move(servOther, servModel) // before the naming: the vector is no row's any more
		refused(t, pool, servNameWithTenants(t, h), "holds vectors of another model or without a model label")
		move(servModel, servOther)

		mustSuccess(t, servNameWithTenants(t, h))
		move(servOther, servModel) // after it: the naming stands
		if m := mustSuccess(t, servName(t, h, servModel)); m["changed"] != false || servPointer(t, pool) != servModel {
			t.Errorf("the naming after the tenant's row moved: %v (pointer %q), want it to stand", m, servPointer(t, pool))
		}
	})
	t.Run("a tenant's vectors alone", func(t *testing.T) {
		pool, h := servSetup(t)
		vector(t, pool, servTenantRow(t, pool, servOther, "acme"), "alone", "acme", 54)
		m := mustSuccess(t, servNameWithTenants(t, h))
		if m["stored_vectors"] != float64(0) || servPointer(t, pool) != servModel {
			t.Errorf("naming beside a tenant's vectors alone = %v, want it named", m)
		}
	})
	t.Run("the statement covers no vector outside the tenant's scopes, and none of another model in them", func(t *testing.T) {
		pool, h := servOwnStore(t)
		row := servTenantRow(t, pool, servOther, "acme")
		vector(t, pool, row, "the tenant's", "acme", 55)
		vector(t, pool, row, "not the tenant's scope", "private", 56)
		refused(t, pool, servNameWithTenants(t, h), "holds vectors of another model or without a model label", `1 vector(s) of \"serv-other\", `)
	})
	t.Run("the vectors of a disabled row are nobody's", func(t *testing.T) {
		pool, h := servOwnStore(t)
		row := servTenantRow(t, pool, servOther, "acme")
		vector(t, pool, row, "the tenant's", "acme", 57)
		if _, err := pool.Exec(ctx, `UPDATE context_backends SET enabled = false WHERE name = $1`, row.Name); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, servNameWithTenants(t, h), "holds vectors of another model or without a model label")
	})
}

func TestEmbedMigrationServingSeesTheOtherInstances(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool, h := servSetup(t)
	ctx := context.Background()
	session := func(app, last string) *pgx.Conn {
		t.Helper()
		cfg := pool.Config().ConnConfig.Copy()
		cfg.RuntimeParams["application_name"] = app
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close(ctx) })
		if _, err := conn.Exec(ctx, last); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	// A row on the model whose endpoint is gone: the other instance is the
	// reason, before any wire call.
	servSeedRow(t, pool, "row-gone", testrefused.URL(t), servModel)
	for _, c := range []struct{ app, last, want string }{
		{"ctxd AAAA1111 v209 env=SEMANTIC_FLOOR", `SELECT 1`, "CTX_SEMANTIC_FLOOR in the environment of ctxd AAAA1111 (pid "},
		{"", `listen "ctx_block_write"`, "a ctxd of an older release (pid "},
	} {
		conn := session(c.app, c.last)
		rec := servName(t, h, servModel)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) || servPointer(t, pool) != "" {
			t.Errorf("naming beside %q = %d %s (pointer %q), want 400 with %q", c.app, rec.Code, rec.Body.String(), servPointer(t, pool), c.want)
		}
		pid := conn.PgConn().PID()
		_ = conn.Close(ctx)
		servAwaitGone(t, pool, pid)
	}
	session("ctxd BBBB2222 v209 env=", `listen "ctx_block_write"`)
	if _, err := pool.Exec(ctx, `UPDATE context_backends SET enabled = false WHERE name = 'row-gone'`); err != nil {
		t.Fatal(err)
	}

	// One that connects while the naming waits for a round is seen under the
	// locks.
	round := servRoundInFlight(t, pool)
	defer func() { _ = round.Rollback(ctx) }()
	res := servAsync(t, h, servModel)
	servAwaitRoundWait(t, pool)
	late := session("", `listen "ctx_block_write"`)
	if err := round.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if rec := <-res; rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "a ctxd of an older release (pid ") || servPointer(t, pool) != "" {
		t.Errorf("naming beside an older ctxd that connected while it waited = %d %s (pointer %q), want 400", rec.Code, rec.Body.String(), servPointer(t, pool))
	}
	pid := late.PgConn().PID()
	_ = late.Close(ctx)
	servAwaitGone(t, pool, pid)

	mustSuccess(t, servName(t, h, servModel))
}

// A settings write that read "no model" is waited for: the naming's answer
// shows its row, written for no model (issue #651, point 10).
func TestEmbedMigrationServingWaitsForAStampingWrite(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool, h := servSetup(t)
	ctx := context.Background()
	write, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = write.Rollback(ctx) }()
	if _, err := store.UpsertSettingStampedDisplacing(ctx, write, "query.semantic_floor", "_global", json.RawMessage(`0.42`), nil); err != nil {
		t.Fatal(err)
	}
	res := servAsync(t, h, servModel)
	select {
	case rec := <-res:
		t.Fatalf("the naming answered %d %s beside a settings write in flight, want it to wait", rec.Code, rec.Body.String())
	case <-time.After(servQuiet):
	}
	if err := write.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	m := mustSuccess(t, <-res)
	if got, want := toJSON(m["cosine_settings"]), `[{"applies":false,"key":"query.semantic_floor","scope":"_global","written_under":""}]`; got != want {
		t.Errorf("cosine_settings = %s, want %s", got, want)
	}
}

// servAwaitGone waits until the server has ended the session pid.
func servAwaitGone(t *testing.T, pool *pgxpool.Pool, pid uint32) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `DO $$ BEGIN
		FOR i IN 1..500 LOOP
			PERFORM pg_stat_clear_snapshot();
			EXIT WHEN NOT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = `+strconv.FormatUint(uint64(pid), 10)+`);
			PERFORM pg_sleep(0.02);
		END LOOP; END $$`); err != nil {
		t.Fatal(err)
	}
}
