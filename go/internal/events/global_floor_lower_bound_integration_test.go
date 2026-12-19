//go:build integration

// Issue #750, the owner's decision of 2026-12-19, in the background: a floor
// the operator sets on pool.scope_sensitivity_floor at _global is a lower
// bound. A row at a tenant's configuration scope (its first owned scope)
// replaced the _global map for every scope of the tenant, so a tenant admin
// could take a scope below the operator's level, or drop it by leaving it
// out, and the embed arm sent the block on at that level.
//
// Issue #758: a stored row whose value the binary cannot read counted as no
// floor: its generation built with the environment's floor in place of the
// row's (in #755's probe the block went to the public backend on every
// background path), and an unreadable pool.llm_audit_min_sensitivity stored
// the model's verdict below the tenant's value.
//
// Fixture: bgSetup (tenant tfb owns tfb:a, tfb:m, tfb:x; tenant tfc owns
// tfc:a; the default tenant), settings written through PUT /api/settings,
// the operator's as a server admin (the row lands at _global, and the write
// reloads the base). The #758 rows are broken past the API, by SQL, and the
// generation of the scope is dropped as the settings listener drops it.
// Every backend takes public only.
//
// RED before the change (origin/root 87cfed51): config_row_lower and
// config_row_omits (the block of tfb:x reaches the public embed backend),
// row_unknown_level and global_row_unknown_level (the same), and
// audit_row_unknown_level (the block is stored internal from llm-audit).
//
//	go test -tags=integration ./internal/events/ -run TestGlobalFloorIsALowerBoundInTheBackground -count=1 -v
package events_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// operatorKey mints a server admin: its settings writes land at _global.
func (f *bgFixture) operatorKey(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	k, plain, err := store.CreateApiKey(ctx, f.pool, "bg-operator", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE context_api_keys SET is_admin = true WHERE id = $1::uuid`, k.ID); err != nil {
		t.Fatal(err)
	}
	return plain
}

// breakRow sets the value of the row on key at scope past the API and drops
// what the settings listener drops on such a write: the scope's generation,
// or for _global the base (a reload).
func (f *bgFixture) breakRow(t *testing.T, key, scope, value string) {
	t.Helper()
	ctx := context.Background()
	tag, err := f.pool.Exec(ctx, `UPDATE context_settings SET value = $3::jsonb WHERE key = $1 AND scope = $2`, key, scope, value)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("premise: break the row of %s at %s: %v", key, scope, err)
	}
	if scope == store.GlobalScope {
		if err := settings.Reload(ctx, f.pool, f.cs); err != nil {
			t.Fatal(err)
		}
		return
	}
	f.cs.InvalidateTenant(scope)
}

func TestGlobalFloorIsALowerBoundInTheBackground(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const floored, first, shared = "bg lb floored tfb:x", "bg lb control tfb:a", "bg lb control shared"

	// The embed arm, with what each case writes before it runs; want says
	// whether the controls (tfb:a, shared) are embedded.
	arm := func(t *testing.T, write func(f *bgFixture), controls bool) {
		t.Helper()
		f, w := bgSetup(t), bgNewWire(t)
		flooredID := f.block(t, bgFloored, floored, bgPublic, nil)
		firstID := f.block(t, bgFirst, first, bgPublic, nil)
		sharedID := f.block(t, "shared", shared, bgPublic, nil)
		write(f)
		s := f.scheduler(t, w, backends.RoleEmbed)
		bound := 30 * time.Second
		if !controls {
			bound = 8 * time.Second // nothing is embedded: the arm runs this long
		}
		runUntil(t, s.RunEmbedBackfillArmForTest, bound, time.Second, func() bool {
			return f.embedded(t, flooredID) || f.embedded(t, sharedID) && f.embedded(t, firstID)
		})
		if w.got("/api/embed", floored) || f.embedded(t, flooredID) {
			t.Errorf("the public-only embed backend received %q, which the operator floored to internal", floored)
		}
		for _, c := range []struct{ id, title string }{{firstID, first}, {sharedID, shared}} {
			if got := w.got("/api/embed", c.title) || f.embedded(t, c.id); got != controls {
				t.Errorf("control %q embedded = %v, want %v", c.title, got, controls)
			}
		}
	}

	t.Run("config_row_lower", func(t *testing.T) {
		arm(t, func(f *bgFixture) {
			f.put(t, f.operatorKey(t), bgFloorKey, `{"`+bgFloored+`":"internal"}`, store.GlobalScope)
			f.put(t, f.adminKey(t, "tfb-admin-a", bgFirst, f.tenant), bgFloorKey, `{"`+bgFloored+`":"public"}`, bgFirst)
		}, true)
	})
	t.Run("config_row_omits", func(t *testing.T) {
		arm(t, func(f *bgFixture) {
			f.put(t, f.operatorKey(t), bgFloorKey, `{"`+bgFloored+`":"internal"}`, store.GlobalScope)
			f.put(t, f.adminKey(t, "tfb-admin-a", bgFirst, f.tenant), bgFloorKey, `{"`+bgHome+`":"personal"}`, bgFirst)
		}, true)
	})

	// #758: the tenant's only floor on tfb:x is a row at tfb:m of an unknown
	// level. tfb sends nothing in the round; the default tenant goes on.
	t.Run("row_unknown_level", func(t *testing.T) {
		f, w := bgSetup(t), bgNewWire(t)
		flooredID := f.block(t, bgFloored, floored, bgPublic, nil)
		sharedID := f.block(t, "shared", shared, bgPublic, nil)
		f.put(t, f.adminKey(t, "tfb-admin", bgHome, f.tenant), bgFloorKey, `{"`+bgFloored+`":"internal"}`, bgHome)
		f.breakRow(t, bgFloorKey, bgHome, `"{\"`+bgFloored+`\":\"bogus\"}"`)
		s := f.scheduler(t, w, backends.RoleEmbed)
		runUntil(t, s.RunEmbedBackfillArmForTest, 30*time.Second, 2*time.Second, func() bool {
			return f.embedded(t, sharedID)
		})
		if !f.embedded(t, sharedID) {
			t.Fatal("premise: the arm did not embed the default tenant's block")
		}
		if w.got("/api/embed", floored) || f.embedded(t, flooredID) {
			t.Errorf("the public-only embed backend received %q, whose floor row could not be read", floored)
		}
	})

	// #758 at _global: the operator's row of an unknown level is the lower
	// bound of every scope; no tenant sends on the arm.
	t.Run("global_row_unknown_level", func(t *testing.T) {
		arm(t, func(f *bgFixture) {
			f.put(t, f.operatorKey(t), bgFloorKey, `{"`+bgFloored+`":"internal"}`, store.GlobalScope)
			f.breakRow(t, bgFloorKey, store.GlobalScope, `"{\"`+bgFloored+`\":\"bogus\"}"`)
		}, false)
	})

	// #758 on pool.llm_audit_min_sensitivity: tfb's row at tfb:m reads
	// "personal" through the API and is then broken. The audit skips tfb and
	// says why; tfc (no rows) is audited.
	t.Run("audit_row_unknown_level", func(t *testing.T) {
		f := bgSetup(t)
		tfb := f.block(t, bgFirst, "bg lb audit tfb", store.SensitivityWrite{}, nil)
		loose := f.block(t, bgLoose, "bg lb audit tfc", store.SensitivityWrite{}, nil)
		f.put(t, f.adminKey(t, "tfb-admin", bgHome, f.tenant), bgAuditMinKey, "personal", bgHome)
		f.breakRow(t, bgAuditMinKey, bgHome, `"bogus"`)
		s := f.scheduler(t, bgNewWire(t))
		s.SetClassifyForTest(func(string, string) (bool, error) { return false, nil })
		if err := s.StartSensitivityAudit(false, 0); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(30 * time.Second)
		for s.SensitivityAuditStatus().Running && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		st := s.SensitivityAuditStatus()
		if st.Running || st.Aborted {
			t.Fatalf("audit did not finish: %+v", st)
		}
		level := func(id string) (string, string) {
			var sens, src string
			if err := f.pool.QueryRow(context.Background(),
				`SELECT sensitivity, sensitivity_source FROM context_blocks WHERE id = $1::uuid`, id).Scan(&sens, &src); err != nil {
				t.Fatal(err)
			}
			return sens, src
		}
		if sens, src := level(loose); sens != string(backends.SensInternal) || src != "llm-audit" {
			t.Fatalf("premise: tfc's block stored %s from %s, want internal from llm-audit", sens, src)
		}
		if sens, src := level(tfb); src != "default" {
			t.Errorf("tfb's audit floor row could not be read, and the audit stored %s from %s all the same", sens, src)
		}
		if !strings.Contains(st.LastError, "tenant floor") {
			t.Errorf("status %+v does not say why a tenant was skipped", st)
		}
	})

	// #758 on the audit's unbounded pass (no tenant is active): it drains
	// scheduler.home_scope, here a scope no tenant owns, on the base, and the
	// owner fold has no owner to read there. The operator's row is broken:
	// the audit stores nothing. Control: the readable row floors the verdict
	// at personal.
	for _, broken := range []bool{false, true} {
		name := "audit_unbound_global_row_control"
		if broken {
			name = "audit_unbound_global_row_unknown_level"
		}
		t.Run(name, func(t *testing.T) {
			const home = "lbu:home"
			f := bgSetup(t)
			op := f.operatorKey(t)
			f.put(t, op, "scheduler.home_scope", home, store.GlobalScope)
			f.put(t, op, bgAuditMinKey, "personal", store.GlobalScope)
			id := f.block(t, home, "bg lb audit unbound", store.SensitivityWrite{}, nil)
			if broken {
				f.breakRow(t, bgAuditMinKey, store.GlobalScope, `"bogus"`)
			}
			if _, err := f.pool.Exec(context.Background(), `UPDATE context_tenants SET status = 'suspended'`); err != nil {
				t.Fatal(err)
			}
			s := f.scheduler(t, bgNewWire(t))
			s.SetClassifyForTest(func(string, string) (bool, error) { return false, nil })
			if err := s.StartSensitivityAudit(false, 0); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(30 * time.Second)
			for s.SensitivityAuditStatus().Running && time.Now().Before(deadline) {
				time.Sleep(50 * time.Millisecond)
			}
			st := s.SensitivityAuditStatus()
			if st.Running || st.Aborted {
				t.Fatalf("audit did not finish: %+v", st)
			}
			var sens, src string
			if err := f.pool.QueryRow(context.Background(),
				`SELECT sensitivity, sensitivity_source FROM context_blocks WHERE id = $1::uuid`, id).Scan(&sens, &src); err != nil {
				t.Fatal(err)
			}
			if !broken {
				if sens != string(backends.SensPersonal) || src != "llm-audit" {
					t.Fatalf("premise: the unbounded audit stored %s from %s, want personal from llm-audit", sens, src)
				}
				return
			}
			if src != "default" {
				t.Errorf("the operator's audit floor row could not be read, and the audit stored %s from %s all the same", sens, src)
			}
		})
	}
}
