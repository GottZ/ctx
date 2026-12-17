//go:build integration

// Harrier wave 1b: a cutover moves the model behind the embed roles, and the
// model API serves those roles to other callers through embedding aliases.
// A consumer that stores what it gets (another ctx embedding through this
// gateway) receives vectors of the new space under the same alias name after
// the confirm — same dimension, no error. The confirm names the aliases with
// their consumers' calls of the last 30 days and refuses while one is in use,
// unless the operator confirms (confirm_gateway_consumers).
//
//   - an enabled embedding alias on role embed with calls in the window
//     refuses the confirm, naming alias, consumer label and count;
//   - calls older than the window, a disabled alias, or an alias on a role
//     the cutover does not move do not refuse;
//   - WithGatewayConsumersConfirmed lets the confirm through and the result
//     carries the aliases.
//
// Run: `go test -tags=integration ./internal/events/ -run TestEmbedCutoverGatewayConsumers -count=1 -v`.
package events

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// seedGatewayUse inserts a consumer and its calls of alias into the hourly
// usage rollup, age before now.
func seedGatewayUse(t *testing.T, pool *pgxpool.Pool, tenant, label, alias string, calls int64, age time.Duration) {
	t.Helper()
	ctx := context.Background()
	var consumer string
	if err := pool.QueryRow(ctx,
		`INSERT INTO context_model_consumers (tenant_id, label) VALUES ($1::uuid, $2)
		 ON CONFLICT (tenant_id, label) DO UPDATE SET label = EXCLUDED.label RETURNING id::text`, tenant, label).Scan(&consumer); err != nil {
		t.Fatalf("seed consumer %s: %v", label, err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_llm_usage_hourly (bucket_start, consumer_id, pipeline, backend_name, model, model_alias, calls)
		 VALUES (date_trunc('hour', now() - $4::interval), $1::uuid, 'gateway-embeddings', 'b', 'm', $2, $3)`,
		consumer, alias, calls, age.String()); err != nil {
		t.Fatalf("seed usage %s/%s: %v", label, alias, err)
	}
}

func seedEmbeddingAlias(t *testing.T, pool *pgxpool.Pool, name, role string, enabled bool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO context_model_aliases (scope, name, kind, role, enabled) VALUES ('_global', $1, 'embedding', $2, $3)`,
		name, role, enabled); err != nil {
		t.Fatalf("seed alias %s: %v", name, err)
	}
}

func TestEmbedCutoverGatewayConsumers(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	var tenant string
	if err := pool.QueryRow(ctx, `INSERT INTO context_tenants (slug, display_name) VALUES ('gw-cut', 'gw-cut') RETURNING id::text`).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	reset := func() {
		resetCutoverFixture(t, pool)
		for _, sql := range []string{`DELETE FROM context_llm_usage_hourly`, `DELETE FROM context_model_aliases`} {
			if _, err := pool.Exec(ctx, sql); err != nil {
				t.Fatalf("reset (%s): %v", sql, err)
			}
		}
	}

	t.Run("quiet_aliases_do_not_refuse", func(t *testing.T) {
		defer reset()
		seedEmbeddingAlias(t, pool, "embed-old-use", "embed", true)
		seedGatewayUse(t, pool, tenant, "old-caller", "embed-old-use", 40, 31*24*time.Hour)
		seedEmbeddingAlias(t, pool, "embed-off", "embed", false)
		seedGatewayUse(t, pool, tenant, "off-caller", "embed-off", 7, time.Hour)
		seedEmbeddingAlias(t, pool, "embed-pinned", "embed-qwen3-8b", true)
		seedGatewayUse(t, pool, tenant, "pinned-caller", "embed-pinned", 9, time.Hour)
		migID := seedConfirmReady(t, pool, 0)
		res, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
		if err != nil {
			t.Fatalf("confirm: %v", err)
		}
		if len(res.GatewayAliases) != 2 {
			t.Errorf("result gateway aliases = %+v, want the two aliases on role embed", res.GatewayAliases)
		}
		if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "back for the next case"); err != nil {
			t.Fatalf("rollback: %v", err)
		}
	})

	// Review of #644 (CodeRabbit T5, architecture finding 1): the aliases
	// were read once, before the endpoint probes and the swap, and the swap
	// did not read them again. A consumer whose first call in the window
	// came between that read and the swap was not refused, and the result
	// reported the earlier read. The swap reads them again under its lock,
	// as the tenant rows: without the statement an active alias refuses, a
	// statement covers the consumers the preflight named, and the result
	// carries what the swap read.
	confirmOrRollBack := func(t *testing.T, migID string, opts ...ConfirmOption) (*EmbedCutoverResult, error) {
		t.Helper()
		res, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID, opts...)
		if err == nil {
			if _, rerr := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "back for the next case"); rerr != nil {
				t.Errorf("rollback: %v", rerr)
			}
		}
		return res, err
	}
	t.Run("a_consumer_that_calls_after_the_preflight_refuses_under_the_lock", func(t *testing.T) {
		defer reset()
		seedEmbeddingAlias(t, pool, "embed", "embed", true)
		migID := seedConfirmReady(t, pool, 0)
		defer func() { confirmBeforeSwapHook = nil }()
		confirmBeforeSwapHook = func() { seedGatewayUse(t, pool, tenant, "late-caller", "embed", 2, 0) }
		_, err := confirmOrRollBack(t, migID)
		if !errors.Is(err, ErrConfirmGatewayConsumers) || !strings.Contains(err.Error(), "late-caller 2") {
			t.Fatalf("confirm error = %v, want ErrConfirmGatewayConsumers naming late-caller", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
			t.Errorf("status = %q, want verifying", st.Status)
		}
	})
	t.Run("a_statement_covers_the_consumers_the_preflight_named", func(t *testing.T) {
		defer reset()
		seedEmbeddingAlias(t, pool, "embed", "embed", true)
		seedGatewayUse(t, pool, tenant, "known-caller", "embed", 5, time.Hour)
		migID := seedConfirmReady(t, pool, 0)
		defer func() { confirmBeforeSwapHook = nil }()
		confirmBeforeSwapHook = func() { seedGatewayUse(t, pool, tenant, "new-caller", "embed", 1, 0) }
		_, err := confirmOrRollBack(t, migID, WithGatewayConsumersConfirmed())
		if !errors.Is(err, ErrConfirmTargetsChanged) || !strings.Contains(err.Error(), "new-caller") {
			t.Fatalf("confirm error = %v, want ErrConfirmTargetsChanged naming new-caller", err)
		}
		// More calls of the consumers it named: the statement holds, and the
		// result carries the swap's read.
		confirmBeforeSwapHook = func() { seedGatewayUse(t, pool, tenant, "known-caller", "embed", 2, 0) }
		res, err := confirmOrRollBack(t, migID, WithGatewayConsumersConfirmed())
		if err != nil {
			t.Fatalf("confirm: %v", err)
		}
		if len(res.GatewayAliases) != 1 || res.GatewayAliases[0].Calls30d != 8 {
			t.Errorf("result gateway aliases = %+v, want embed with the 8 calls the swap read", res.GatewayAliases)
		}
	})

	// Review of #644 (architecture finding 2): the rollup records an alias
	// by name, and the read gave every alias the calls of its name — a
	// _global alias without a consumer of its own was shown with the
	// consumers of a tenant alias of the same name, and refused. A
	// consumer's calls go to the alias the name resolves to for it (the
	// gateway's rule: its tenant scope's alias when one is present, else the
	// _global one; a ctx peer sees _global only).
	t.Run("a_tenant_alias_and_a_global_alias_of_one_name_count_their_own_consumers", func(t *testing.T) {
		defer reset()
		seedEmbeddingAlias(t, pool, "embed", "embed", true)
		if _, err := pool.Exec(ctx, `INSERT INTO context_model_aliases (scope, name, kind, role, enabled) VALUES ('gw-scope', 'embed', 'embedding', 'embed', true)`); err != nil {
			t.Fatal(err)
		}
		var consumer string
		if err := pool.QueryRow(ctx,
			`INSERT INTO context_model_consumers (tenant_id, label, tenant_scope) VALUES ($1::uuid, 'tenant-caller', 'gw-scope') RETURNING id::text`, tenant).Scan(&consumer); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_llm_usage_hourly (bucket_start, consumer_id, pipeline, backend_name, model, model_alias, calls)
			 VALUES (date_trunc('hour', now() - interval '1 hour'), $1::uuid, 'gateway-embeddings', 'b', 'm', 'embed', 4)`, consumer); err != nil {
			t.Fatal(err)
		}
		migID := seedConfirmReady(t, pool, 0)
		aliases, err := GatewayEmbedAliases(ctx, pool)
		if err != nil {
			t.Fatalf("GatewayEmbedAliases: %v", err)
		}
		calls := map[string]int64{}
		for _, a := range aliases {
			calls[a.Scope] = a.Calls30d
		}
		if len(aliases) != 2 || calls["_global"] != 0 || calls["gw-scope"] != 4 {
			t.Errorf("aliases = %+v, want _global embed without calls and gw-scope embed with tenant-caller's 4", aliases)
		}
		_, err = confirmOrRollBack(t, migID)
		if !errors.Is(err, ErrConfirmGatewayConsumers) || !strings.Contains(err.Error(), "embed (gw-scope, role embed): tenant-caller 4") ||
			strings.Contains(err.Error(), "embed (_global") {
			t.Fatalf("confirm error = %v, want ErrConfirmGatewayConsumers naming the tenant alias only", err)
		}
	})

	t.Run("an_active_alias_refuses_and_is_named", func(t *testing.T) {
		defer reset()
		seedEmbeddingAlias(t, pool, "embed", "embed", true)
		seedGatewayUse(t, pool, tenant, "damien", "embed", 5000, time.Hour)
		seedGatewayUse(t, pool, tenant, "damien", "embed", 505, 48*time.Hour)
		seedGatewayUse(t, pool, tenant, "other-ctx", "embed", 3, 2*time.Hour)
		migID := seedConfirmReady(t, pool, 0)

		aliases, err := GatewayEmbedAliases(ctx, pool)
		if err != nil {
			t.Fatalf("GatewayEmbedAliases: %v", err)
		}
		if len(aliases) != 1 || aliases[0].Calls30d != 5508 || len(aliases[0].Consumers) != 2 ||
			aliases[0].Consumers[0].Label != "damien" || aliases[0].Consumers[0].Calls30d != 5505 {
			t.Errorf("aliases = %+v, want embed with damien 5505 and other-ctx 3", aliases)
		}
		// The last call: the start of the latest hour with a call — damien's
		// newest is an hour ago, other-ctx's two hours ago.
		damienLast := aliases[0].Consumers[0].LastCallAt
		var want time.Time
		if err := pool.QueryRow(ctx, `SELECT date_trunc('hour', now() - interval '1 hour')`).Scan(&want); err != nil {
			t.Fatal(err)
		}
		if !damienLast.Equal(want) ||
			aliases[0].LastCallAt == nil || !aliases[0].LastCallAt.Equal(want) {
			t.Errorf("last call: damien %v, alias %v, want %v", damienLast, aliases[0].LastCallAt, want)
		}

		_, err = ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
		if !errors.Is(err, ErrConfirmGatewayConsumers) || !strings.Contains(err.Error(), "embed (_global, role embed): damien 5505, last ") ||
			!strings.Contains(err.Error(), "other-ctx 3, last ") || !strings.Contains(err.Error(), "pin/embed") {
			t.Fatalf("confirm error = %v, want ErrConfirmGatewayConsumers naming the alias and its consumers", err)
		}
		if st := readMigrationRow(t, pool, migID); st.Status != "verifying" {
			t.Errorf("status = %q, want verifying", st.Status)
		}
		res, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID, WithGatewayConsumersConfirmed())
		if err != nil {
			t.Fatalf("confirm with the consumers confirmed: %v", err)
		}
		if len(res.GatewayAliases) != 1 || res.GatewayAliases[0].Alias != "embed" {
			t.Errorf("result gateway aliases = %+v", res.GatewayAliases)
		}
	})

	// Review of #644 (CodeRabbit T6): an alias name has up to 128
	// characters, the usage rollup keeps the first 100 of it (migration
	// 159). The calls of a longer name were never found, and its consumers
	// passed the confirm unnamed. The call goes in through the request log,
	// as the gateway writes it.
	t.Run("an_alias_name_longer_than_the_rollup_keeps_counts_its_calls", func(t *testing.T) {
		defer reset()
		long := strings.Repeat("a", 101)
		seedEmbeddingAlias(t, pool, long, "embed", true)
		var consumer string
		if err := pool.QueryRow(ctx, `INSERT INTO context_model_consumers (tenant_id, label) VALUES ($1::uuid, 'long-caller') RETURNING id::text`, tenant).Scan(&consumer); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_llm_log (pipeline, model, host, metadata, consumer_id)
			 VALUES ($1, 'm', 'h', jsonb_build_object('gw', jsonb_build_object('alias', $2::text)), $3::uuid)`,
			llmlog.PipelineGatewayEmbeddings, long, consumer); err != nil {
			t.Fatal(err)
		}
		migID := seedConfirmReady(t, pool, 0)
		aliases, err := GatewayEmbedAliases(ctx, pool)
		if err != nil {
			t.Fatalf("GatewayEmbedAliases: %v", err)
		}
		if len(aliases) != 1 || aliases[0].Calls30d != 1 {
			t.Errorf("aliases = %+v, want the long alias with its one call", aliases)
		}
		if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID); !errors.Is(err, ErrConfirmGatewayConsumers) || !strings.Contains(err.Error(), "long-caller 1") {
			t.Fatalf("confirm error = %v, want ErrConfirmGatewayConsumers naming long-caller", err)
		}
	})
}
