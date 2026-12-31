package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// LoadDreamInstallDefault reads context_install.dream_default (migration 192,
// issue #492): the value dream.enabled takes on this database when
// CTX_DREAM_ENABLED is not set — true on a database whose first migration run
// installed it, false on one an upgrade reached. A missing row reads false,
// the built-in default: nothing in ctx deletes the row, and a database
// without it is no installation the migration recorded as new.
func LoadDreamInstallDefault(ctx context.Context, q pgxdb.Rower) (bool, error) {
	return loadInstallDefault(ctx, q, "dream", `SELECT dream_default FROM context_install WHERE singleton`)
}

// LoadSearchInstallDefault reads
// context_install.leave_out_never_ranked_default (migration 218, issue #342):
// the value search.leave_out_never_ranked takes on this database when neither
// the environment nor a settings row sets it. true on a database whose first
// migration run had migration 218, false on one an upgrade reached and where
// the row is missing.
func LoadSearchInstallDefault(ctx context.Context, q pgxdb.Rower) (bool, error) {
	return loadInstallDefault(ctx, q, "search", `SELECT leave_out_never_ranked_default FROM context_install WHERE singleton`)
}

// loadInstallDefault reads one default of the row of context_install; without
// the row it is false.
func loadInstallDefault(ctx context.Context, q pgxdb.Rower, name, query string) (bool, error) {
	var on bool
	err := q.QueryRow(ctx, query).Scan(&on)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: load the installation's %s default: %w", name, err)
	}
	return on, nil
}
