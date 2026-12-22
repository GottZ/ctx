//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// TestSensitivityGuardBesideAnotherWrite: whether a PUT or a DELETE needs the
// confirm is decided on the rows of the level, before the transaction that
// writes. Another write that commits in between is not lost: the answer is a
// 409, and what the other one wrote stays (the review of PR #812). A row that
// was not there is one of these rows, and so is the one at _global, which gives
// the level once the tenant's row is gone. One that wrote the same value
// changed nothing.
func TestSensitivityGuardBesideAnotherWrite(t *testing.T) {
	a, base := newSSAPI(t)
	ctx := context.Background()
	const key, credentials, internal = settings.AuditMinKey, `"credentials"`, `"internal"`
	for i, c := range []struct {
		name        string
		global, row string // before; "" is no row
		method      string
		query       string
		value       string // of a PUT
		at, other   string // what the other write sets, "" at the tenant's scope
		sql         bool   // it is no request: it does not take the lock
		want        int
	}{
		{name: "a DELETE of a row that was raised", row: "internal", method: http.MethodDelete, other: credentials, want: http.StatusConflict},
		{name: "a confirmed one", row: "personal", method: http.MethodDelete, query: "?" + twConfirmed, other: credentials, want: http.StatusConflict},
		{name: "a DELETE where no row was", method: http.MethodDelete, other: credentials, want: http.StatusConflict},
		{name: "a DELETE whose level _global gave", global: "credentials", row: "credentials", method: http.MethodDelete, at: store.GlobalScope, other: internal, want: http.StatusConflict},
		{name: "a PUT over a row that was raised", row: "internal", method: http.MethodPut, value: "personal", other: credentials, want: http.StatusConflict},
		{name: "a PUT where no row was", method: http.MethodPut, value: "internal", other: credentials, want: http.StatusConflict},
		{name: "a DELETE of a row that SQL raised", row: "internal", method: http.MethodDelete, other: credentials, sql: true, want: http.StatusConflict},
		{name: "a DELETE whose level at _global SQL lowered", global: "credentials", row: "credentials", method: http.MethodDelete, at: store.GlobalScope, other: internal, sql: true, want: http.StatusConflict},
		{name: "a DELETE beside the same value", row: "internal", method: http.MethodDelete, other: internal, want: http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			tn := a.tenant(fmt.Sprintf("ssg%d", i))
			scope := c.at
			if scope == "" {
				scope = tn.home
			}
			if c.global != "" {
				a.setting(ssOperatorKey, http.MethodPut, key, "", c.global)
				defer a.setting(ssOperatorKey, http.MethodDelete, key, "?"+twConfirmed, nil)
			}
			if c.row != "" {
				a.setting(tn.owner, http.MethodPut, key, "", c.row)
			}
			// The other write has the lock of the setting and its row, and
			// commits once this one waits for either, or answered without.
			tx, err := base.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck // committed below
			if !c.sql {
				if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('ctx:setting'), hashtext($1))`, key); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.UpsertSetting(ctx, tx, key, scope, json.RawMessage(c.other), nil); err != nil {
				t.Fatal(err)
			}
			type answer struct {
				code int
				body string
			}
			done := make(chan answer, 1)
			go func() {
				code, body := a.do(tn.owner, c.method, "/api/settings/"+key+c.query, map[string]any{"value": c.value})
				done <- answer{code, body}
			}()
			var got *answer
			for deadline := time.Now().Add(20 * time.Second); got == nil; time.Sleep(5 * time.Millisecond) {
				var waiting int
				if err := base.pool.QueryRow(ctx, `SELECT count(*)::int FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting > 0 {
					break
				}
				select {
				case g := <-done:
					got = &g
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("the request neither waits nor answers")
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if got == nil {
				g := <-done
				got = &g
			}
			if got.code != c.want || c.want == http.StatusConflict && !strings.Contains(got.body, "changed while the request ran") {
				t.Errorf("%d %s, want %d", got.code, got.body, c.want)
			}
			if c.want != http.StatusConflict {
				return
			}
			if now, _ := scopeRowValue(t, base.pool, key, scope); now != c.other {
				t.Errorf("the row at %s is %q, want what the other write set: %s", scope, now, c.other)
			}
			if c.at != "" {
				if now, _ := scopeRowValue(t, base.pool, key, tn.home); now != `"`+c.row+`"` {
					t.Errorf("the tenant's row is %q, want the %q it was", now, c.row)
				}
			}
		})
	}
}

// TestSensitivityGuardReadsTheRows: a PUT asks for the confirm by the rows of
// the level it writes, not by the generation this process serves. That one can
// be from before a row was raised, by another request here that did not reload
// yet or by another instance. And a server-admin's is the one of its own home
// scope, whose row says nothing about _global.
func TestSensitivityGuardReadsTheRows(t *testing.T) {
	a, base := newSSAPI(t)
	ctx := context.Background()
	tn := a.tenant("ssg")
	raise := func(key, scope string) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, base.pool, func(tx pgx.Tx) error {
			return store.UpsertSetting(ctx, tx, key, scope, json.RawMessage(`"credentials"`), nil)
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{settings.AuditMinKey, "pool.default_query_sensitivity"} {
		a.setting(tn.owner, http.MethodPut, key, "", "personal")
		raise(key, tn.home)
		code, body := a.do(tn.owner, http.MethodPut, "/api/settings/"+key, map[string]any{"value": "personal"})
		if code != http.StatusUnprocessableEntity || !strings.Contains(body, "lowering credentials → personal") {
			t.Errorf("PUT %s below a row this process did not load: %d %s, want 422", key, code, body)
		}
		if now, _ := scopeRowValue(t, base.pool, key, tn.home); now != `"credentials"` {
			t.Errorf("%s: the row is %q, want the raised one", key, now)
		}
	}

	var home string
	if err := base.pool.QueryRow(ctx, `SELECT home_scope FROM context_api_keys WHERE label = 'ss-operator'`).Scan(&home); err != nil || home == store.GlobalScope {
		t.Fatalf("premise: the operator's home scope: %q, %v", home, err)
	}
	raise(settings.AuditMinKey, home)
	if err := settings.Reload(ctx, base.pool, base.cfg); err != nil {
		t.Fatal(err)
	}
	code, body := a.do(ssOperatorKey, http.MethodPut, "/api/settings/"+settings.AuditMinKey, map[string]any{"value": "personal"})
	if code != http.StatusOK || strings.Contains(body, "lowered") {
		t.Errorf("the server-admin raises _global beside a higher row at its home scope: %d %s, want 200 and nothing lowered", code, body)
	}
}
