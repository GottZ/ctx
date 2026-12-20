//go:build integration

// Issue #750, after #762: a start whose settings read fails. settings.Bootstrap
// went on with the environment's values when loadOverrideRows failed: no
// _global floor row, nothing marked refused. Until the first reload read the
// settings, every tenant without a floor row of its own and the default tenant
// sent on no floor, and the audit stored its verdict on the environment's
// floor, below what the operator set at _global.
//
// The start is the production one: the operator's rows are written through
// PUT /api/settings first, then the base is what settings.Bootstrap returns
// when its read fails (a context that ended before the read, the same branch
// as an unreachable database or a missing table) and a reload that reads the
// rows replaces it, as the settings listener does on its first connect.
//
// RED before the change (origin/root fc7cc9ca): unread_start (the public-only
// embed backend receives the floored block before the reload) and
// audit_unread_start (the audit stores internal, the environment's floor,
// under the operator's personal). The control readable_start_no_rows passes
// before and after: a start that reads the settings and finds no floor row
// holds nothing.
//
//	go test -tags=integration ./internal/events/ -run TestStartWithoutSettingsSendsNothingOnTheFloor -count=1 -v
package events_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
)

// bootBase replaces the fixture's base with what settings.Bootstrap returns,
// its read of the rows failing when unread is set.
func (f *bgFixture) bootBase(t *testing.T, unread bool) {
	t.Helper()
	envCfg, envIssues := config.FromEnv()
	envIssues = append(envIssues, config.Validate(envCfg)...)
	ctx := context.Background()
	if unread {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		ctx = cctx
	}
	cfg, _ := settings.Bootstrap(ctx, f.pool, envCfg, envIssues)
	if err := f.cs.Replace(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestStartWithoutSettingsSendsNothingOnTheFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const floored, first, shared = "bg boot floored tfb:x", "bg boot control tfb:a", "bg boot control shared"

	for _, c := range []struct {
		name     string
		global   bool // the operator floors tfb:x at _global before the start
		unread   bool // the start's read of the rows fails
		controls bool // the controls are embedded before the reload
	}{
		{"unread_start", true, true, false},
		{"readable_start_no_rows", false, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, w := bgSetup(t), bgNewWire(t)
			flooredID := f.block(t, bgFloored, floored, bgPublic, nil)
			firstID := f.block(t, bgFirst, first, bgPublic, nil)
			sharedID := f.block(t, "shared", shared, bgPublic, nil)
			if c.global {
				f.put(t, f.operatorKey(t), bgFloorKey, `{"`+bgFloored+`":"internal"}`, store.GlobalScope)
			}
			f.bootBase(t, c.unread)
			s := f.scheduler(t, w, backends.RoleEmbed)
			bound := 30 * time.Second
			if !c.controls {
				bound = 8 * time.Second // nothing is embedded: the arm runs this long
			}
			runUntil(t, s.RunEmbedBackfillArmForTest, bound, time.Second, func() bool {
				return f.embedded(t, flooredID) || f.embedded(t, sharedID) && f.embedded(t, firstID)
			})
			if c.global && (w.got("/api/embed", floored) || f.embedded(t, flooredID)) {
				t.Errorf("the public-only embed backend received %q before the settings were read; the operator floored it to internal", floored)
			}
			if !c.global && !f.embedded(t, flooredID) {
				t.Errorf("a start that read the settings and found no floor row held %q", floored)
			}
			for _, b := range []struct{ id, title string }{{firstID, first}, {sharedID, shared}} {
				if got := w.got("/api/embed", b.title) || f.embedded(t, b.id); got != c.controls {
					t.Errorf("control %q embedded before the reload = %v, want %v", b.title, got, c.controls)
				}
			}
			if !c.unread {
				return
			}

			// A reload whose read fails keeps the active generation, the
			// stopped one (the listener retries it in the background).
			cctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := settings.Reload(cctx, f.pool, f.cs); err == nil {
				t.Fatal("premise: a reload on an ended context read the rows")
			}
			if !f.cs.Snapshot().RowRefused(bgFloorKey) {
				t.Errorf("a failed reload replaced the stopped generation: the floor key is no longer marked refused")
			}

			// A reload that reads the rows lifts the stop: the controls go on,
			// the floored block stays off the public-only backend.
			if err := settings.Reload(context.Background(), f.pool, f.cs); err != nil {
				t.Fatal(err)
			}
			runUntil(t, s.RunEmbedBackfillArmForTest, 30*time.Second, time.Second, func() bool {
				return f.embedded(t, flooredID) || f.embedded(t, sharedID) && f.embedded(t, firstID)
			})
			if !f.embedded(t, sharedID) || !f.embedded(t, firstID) {
				t.Errorf("after the reload read the settings the controls are not embedded")
			}
			if w.got("/api/embed", floored) || f.embedded(t, flooredID) {
				t.Errorf("after the reload the public-only embed backend received %q, which the operator floored to internal", floored)
			}
		})
	}

	// The audit's floor: the operator raised it to personal at _global; the
	// start does not read that row. The audit stores nothing until a reload,
	// then personal. Its unbounded pass (no tenant is active) drains
	// scheduler.home_scope, private by default.
	t.Run("audit_unread_start", func(t *testing.T) {
		f := bgSetup(t)
		f.put(t, f.operatorKey(t), bgAuditMinKey, "personal", store.GlobalScope)
		id := f.block(t, "private", "bg boot audit", store.SensitivityWrite{}, nil)
		if _, err := f.pool.Exec(context.Background(), `UPDATE context_tenants SET status = 'suspended'`); err != nil {
			t.Fatal(err)
		}
		f.bootBase(t, true)
		s := f.scheduler(t, bgNewWire(t))
		s.SetClassifyForTest(func(string, string) (bool, error) { return false, nil })
		audit := func() auditOutcome {
			t.Helper()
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
			return auditOutcome{lastError: st.LastError}
		}
		level := func() (string, string) {
			t.Helper()
			var sens, src string
			if err := f.pool.QueryRow(context.Background(),
				`SELECT sensitivity, sensitivity_source FROM context_blocks WHERE id = $1::uuid`, id).Scan(&sens, &src); err != nil {
				t.Fatal(err)
			}
			return sens, src
		}
		st := audit()
		if sens, src := level(); src != "default" {
			t.Errorf("the start did not read the operator's audit floor, and the audit stored %s from %s all the same", sens, src)
		}
		if !strings.Contains(st.lastError, "tenant floor") {
			t.Errorf("audit last error %q does not say why it stored nothing", st.lastError)
		}
		if err := settings.Reload(context.Background(), f.pool, f.cs); err != nil {
			t.Fatal(err)
		}
		audit()
		if sens, src := level(); sens != string(backends.SensPersonal) || src != "llm-audit" {
			t.Errorf("after the reload the audit stored %s from %s, want personal from llm-audit (the operator's floor)", sens, src)
		}
	})
}

// auditOutcome is what the audit case reads of the audit's status.
type auditOutcome struct{ lastError string }
