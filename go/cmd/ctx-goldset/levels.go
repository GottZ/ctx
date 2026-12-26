package main

import (
	"cmp"
	"context"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/goldset"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// levels are the effective levels of the blocks ids, and the level of a
// question that states none: what a call of the server would send them at
// (issue #750). Nothing of the rule is written here. The block's level is
// store.FetchSensitivities, the floor of its scope settings.OwnerFloor (what
// the scope's owner and the operator set), over the configuration the server
// builds from the environment and context_settings (settings.Bootstrap,
// settings.TenantOverlay), and the question's level its
// pool.default_query_sensitivity. A floor that cannot be read is an error, and
// the run sends nothing. The tool acts for no key, so no caller's floor is
// folded in.
func (c *common) levels(ctx context.Context, ids []string) (levels goldset.Levels, question backends.Sensitivity, err error) {
	dsn, err := c.dsnOrEnv()
	if err != nil {
		return nil, "", err
	}
	pcfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, "", err
	}
	// The guard of goldset.Open: this tool never writes to the corpus.
	pcfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pcfg.ConnConfig.RuntimeParams["application_name"] = "ctx-goldset"
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, "", err
	}
	defer pool.Close()

	// The configuration build refuses every settings row in an environment
	// without a database password. With -dsn the DSN connects, with a password
	// or without one (peer authentication), and the build only wants a value.
	if os.Getenv("CONTEXT_DB_PASSWORD") == "" {
		if err := os.Setenv("CONTEXT_DB_PASSWORD", cmp.Or(pcfg.ConnConfig.Password, "not in the DSN")); err != nil {
			return nil, "", err
		}
	}
	env, issues := config.FromEnv()
	cfg, _ := settings.Bootstrap(ctx, pool, env, issues)
	gens := config.NewStore(cfg)
	gens.SetOverlay(settings.TenantOverlay(pool))

	stored, err := store.FetchSensitivities(ctx, pool, ids)
	if err != nil {
		return nil, "", err
	}
	scopes := make([]string, 0, len(stored))
	for _, b := range stored {
		scopes = append(scopes, b.Scope)
	}
	floor, err := settings.OwnerFloor(ctx, pool, gens, cfg.Pool.ScopeSensitivityFloor, scopes)
	if err != nil {
		return nil, "", fmt.Errorf("the sensitivity floor of the blocks could not be read, nothing is sent: %w", err)
	}
	levels = make(goldset.Levels, len(stored))
	for id, b := range stored {
		levels[id] = floor.Apply(b.Sensitivity, b.Scope)
	}
	return levels, cfg.Pool.DefaultQuerySensitivity, nil
}
