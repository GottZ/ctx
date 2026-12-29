//go:build integration

// Two tenants deleted at once, whose keys wrote into each other's scopes (two
// server-admins with homes of their own): a project and both its secrets,
// settings, the quota, chat sessions, the write log. The one delete drains
// its scopes table by table while the other's key step takes its keys out of
// those very rows, in the order of its statements and of the foreign keys. The
// steps of two deletes take turns (store.pruneTurn), so neither holds a row
// while it waits for one the other holds (issue #619).
//
//	go test -tags=integration ./internal/forge/ -run TestTwoTenantDeletes -count=1 -v
package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/store"
)

// twoTenants makes two tenants with a project each, and a key each that wrote
// into the other's scope.
func (e *matrixEnv) twoTenants(t *testing.T, slug string, turned bool) (a, b matrixRound) {
	t.Helper()
	ctx := context.Background()
	side := func(slug string) matrixRound {
		r := matrixRound{p: lockOrderProject(t, e.pool, slug), slug: slug}
		r.deleted = r.p.TenantID
		key, _, err := store.CreateApiKey(ctx, e.pool, slug+"-key", r.p.Scope, nil, r.deleted)
		if err != nil {
			t.Fatal(err)
		}
		r.goingID, r.going = key.ID, store.WithRequestKey(ctx, store.RequestKey{ID: key.ID, HomeScope: r.p.Scope})
		return r
	}
	a, b = side(slug+"a"), side(slug+"b")
	for _, s := range []struct{ of, by matrixRound }{{a, b}, {b, a}} {
		if _, err := e.pool.Exec(ctx, `UPDATE context_projects SET created_by = $2::uuid WHERE id = $1::uuid`, s.of.p.ID, s.by.goingID); err != nil {
			t.Fatal(err)
		}
		set := []func() error{
			func() error { return e.webhookSecret(s.by.going, s.of.p, true) },
			func() error { return e.m.SetToken(s.by.going, s.of.p, "token") },
		}
		if turned { // the older secret behind the newer one in the table
			set = append(set, set[0])
		}
		for _, f := range set {
			if err := f(); err != nil {
				t.Fatal(err)
			}
		}
		err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			for _, key := range []string{"search.leave_out_never_ranked", "rerank.enabled"} {
				if err := store.UpsertSetting(ctx, tx, key, s.of.p.Scope, json.RawMessage(`true`), &s.by.goingID); err != nil {
					return err
				}
			}
			for _, sql := range []string{
				`INSERT INTO context_tenant_quota (scope, updated_by) VALUES ($1, $2::uuid)`,
				`INSERT INTO context_chat_sessions (scope, read_scopes, created_by) SELECT $1::text, ARRAY[$1::text], $2::uuid FROM generate_series(1, 3)`,
				`INSERT INTO context_write_log (decision, scope, api_key_id) SELECT 'keep', $1::text, $2::uuid FROM generate_series(1, 3)`,
			} {
				if _, err := tx.Exec(ctx, sql, s.of.p.Scope, s.by.goingID); err != nil {
					return fmt.Errorf("%s: %w", sql, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return a, b
}

func TestTwoTenantDeletesSideBySideEndWithoutADeadlock(t *testing.T) {
	repeat := lockRounds(t)
	holds := map[string]string{
		"project":        `SELECT 1 FROM context_projects WHERE scope = $1 FOR UPDATE`,
		"older secret":   `SELECT 1 FROM context_secrets WHERE scope = $1 AND name LIKE 'webhook.%' FOR UPDATE`,
		"newer secret":   `SELECT 1 FROM context_secrets WHERE scope = $1 AND name LIKE 'forge.%' FOR UPDATE`,
		"a setting":      `SELECT 1 FROM context_settings WHERE scope = $1 AND key LIKE 'search.%' FOR UPDATE`,
		"the quota":      `SELECT 1 FROM context_tenant_quota WHERE scope = $1 FOR UPDATE`,
		"a chat session": `SELECT 1 FROM context_chat_sessions WHERE id = (SELECT id FROM context_chat_sessions WHERE scope = $1 ORDER BY id OFFSET 1 LIMIT 1) FOR UPDATE`,
		"a log entry":    `SELECT 1 FROM context_write_log WHERE id = (SELECT id FROM context_write_log WHERE scope = $1 ORDER BY id OFFSET 1 LIMIT 1) FOR UPDATE`,
	}
	for _, first := range []string{"secrets", "projects"} {
		t.Run(first+" first", func(t *testing.T) {
			e := newMatrixEnv(t, first)
			n, rounds, bad := 0, 0, 0
			for name, hold := range holds {
				t.Run(name, func(t *testing.T) {
					for k := range 4 * repeat {
						n++
						rounds++
						a, b := e.twoTenants(t, fmt.Sprintf("tw%c%d", first[0], n), k&1 == 1)
						if k&2 == 2 {
							a, b = b, a
						}
						if err := e.deleteBoth(t, a, b, hold); err != nil {
							bad++
							t.Errorf("round %d: %v", k, err)
						}
					}
				})
			}
			t.Logf("%d rounds, %d not clean; the database counts %d deadlocks", rounds, bad, e.deadlocks(t))
		})
	}
}

// deleteBoth deletes both tenants while a row in b's scope is held: the
// delete of a first, whose key step wants the row for its key, then b's.
func (e *matrixEnv) deleteBoth(t *testing.T, a, b matrixRound, hold string) error {
	t.Helper()
	ctx := context.Background()
	tx, err := e.conn.Begin(ctx) //nolint:forbidigo // the row is held across steps of the test
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a round that stops early lets the row go
	if tag, err := tx.Exec(ctx, hold, b.p.Scope); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("hold: %v, %v", tag, err)
	}
	var since time.Time
	if err := e.watch.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&since); err != nil {
		t.Fatal(err)
	}
	var errs [2]error
	var done [2]chan struct{}
	for i, r := range []matrixRound{a, b} {
		done[i] = make(chan struct{})
		go func() {
			defer close(done[i])
			errs[i] = store.PruneTenant(ctx, e.pool, r.deleted, store.APIStamp("", "two"))
		}()
		if i == 0 {
			e.stands(t, since, done[0])
		} else {
			e.stands(t, since, done[0], done[1])
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	within(t, "the first delete", (<-chan struct{})(done[0]))
	within(t, "the second delete", (<-chan struct{})(done[1]))
	if err := errors.Join(errs[0], errs[1]); err != nil {
		return err
	}
	var left int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM context_tenants WHERE id IN ($1::uuid, $2::uuid)`, a.deleted, b.deleted).Scan(&left); err != nil || left != 0 {
		return fmt.Errorf("%d tenant row(s) left, %w", left, err)
	}
	return nil
}
