//go:build integration

// A raised floor holds for the owner fold of the query path although a build
// of the row's generation read the old row and finished after the write's
// NOTIFY (issue #749). Tenant tfr keeps its floor row at tfr:m, not at its
// first scope, so a reader of tfr:x gets the floor from the generation
// config.Store builds for tfr:m (foldOtherRows, foldRowsBesideTheConfigs).
// The overlay is the production one, held after it read the rows; the write
// goes through PUT /api/settings, whose own reload runs on the API's store;
// this store learns of it the way another instance does, through the
// listener's dispatch of the trigger's payload (InvalidateTenant).
//
// RED before the fix, in both arm modes: the read after the write folded the
// old row's public, so a public block of tfr:x went on below the raised
// floor until the next write at tfr:m or the next base reload.
//
//	go test -tags=integration ./internal/handler/ -run TestRaisedFloorHoldsOverAnOvertakenRowBuild -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/settings"
)

func TestRaisedFloorHoldsOverAnOvertakenRowBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := tfrSetup(t)
	reader := f.key(t, "tfr-x", tfrFloored, nil, f.tenant, auth.RoleMember)
	payload, _ := json.Marshal(map[string]string{"entity": "context_settings", "op": "UPDATE", "scope": tfrHome})

	for _, m := range armModes {
		t.Run(m.name, func(t *testing.T) {
			f.setFloor(t, f.admin, map[string]string{tfrFloored: string(backends.SensPublic)}, tfrHome)
			cs := f.configStore(!m.everyScope)
			prod := settings.TenantOverlay(f.pool)
			enter, release := make(chan struct{}), make(chan struct{})
			var held atomic.Bool
			cs.SetOverlay(func(ctx context.Context, base *config.Config, scope string) (*config.Config, error) {
				cfg, err := prod(ctx, base, scope) // the read of the rows
				if scope == tfrHome && held.CompareAndSwap(false, true) {
					close(enter)
					<-release
				}
				return cfg, err
			})
			listener := events.NewSettingsWriteHandler(f.pool, cs, nil, nil)
			keyCtx := context.WithValue(context.Background(), authResultKey, reader)
			h := NewQueryHandler(f.pool, cs, nil, nil, f.reg, nil)
			stage := func() (backends.Sensitivity, error) {
				caller := cs.SnapshotForRequest(keyCtx).Pool.ScopeSensitivityFloor
				floor, err := h.backfillFloor(keyCtx, caller, reader.ReadScopes, m.everyScope)
				if err != nil {
					return "", err
				}
				return floor.Apply(backends.SensPublic, tfrFloored), nil
			}

			type result struct {
				level backends.Sensitivity
				err   error
			}
			first := make(chan result, 1)
			go func() { l, err := stage(); first <- result{l, err} }()
			select {
			case <-enter:
			case r := <-first:
				t.Fatalf("premise: the fold did not build the generation of %s (level %s, error %v)", tfrHome, r.level, r.err)
			case <-time.After(30 * time.Second):
				t.Fatalf("premise: the fold did not build the generation of %s within 30 s", tfrHome)
			}
			f.setFloor(t, f.admin, map[string]string{tfrFloored: string(backends.SensInternal)}, tfrHome)
			if err := listener.HandleNotification(context.Background(), &pgconn.Notification{Channel: "ctx_settings_write", Payload: string(payload)}, nil); err != nil {
				t.Fatalf("listener dispatch: %v", err)
			}
			close(release)
			if r := <-first; r.err != nil {
				t.Fatalf("the fold that started before the write: %v", r.err)
			}
			for i := range 2 {
				got, err := stage()
				if err != nil {
					t.Fatalf("fold %d after the write: %v", i+1, err)
				}
				if got != backends.SensInternal {
					t.Errorf("fold %d after the write: a public block of %s goes on at %s, want internal (the raised floor)", i+1, tfrFloored, got)
				}
			}
		})
	}
}
