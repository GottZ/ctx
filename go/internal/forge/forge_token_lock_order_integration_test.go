//go:build integration

// The writers of a project's forge token take their locks in one order —
// the request's gate, the project row, then the token's secret row: the
// token set (SyncManager.SetToken), the PATCH that drops a token
// (store.UpdateProject) and the project delete (store.DeleteProject).
// Before, the token set and the delete took the secret row first and the
// PATCH locked the secret row only when it was visible: a PATCH that met two
// token sets of a project's first token ended in a deadlock (40P01, a 500 for
// the request PostgreSQL rolled back), a PATCH that met a token rotation did
// so as soon as its secret lock went, and a delete that waited behind a first
// token set left that token's sealed secret behind with no project naming it.
//
// Each test holds the project row in a transaction of its own while the
// writers queue up behind it in a known order, then lets them go.
//
//	go test -tags=integration ./internal/forge/ -run 'TestTwoTokenSetsAndAPatch|TestATokenRotationAndAPatch|TestADeleteBehindATokenSet|TestATenantDeleteWaits' -count=1 -v
package forge

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	lockOrderA = "https://forge-a.example.com/api/v3"
	lockOrderB = "https://forge-b.example.com/api/v3"
)

func lockOrderForge(base string) json.RawMessage {
	return json.RawMessage(`{"kind":"github","owner":"o","repo":"r","api_base":"` + base + `"}`)
}

// lockOrderEnv is a sync manager with a sealbox over a fresh database.
func lockOrderEnv(t *testing.T) (*pgxpool.Pool, *SyncManager) {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	box, err := sealbox.New(hex.EncodeToString([]byte(strings.Repeat("o", 32))), "")
	if err != nil {
		t.Fatal(err)
	}
	m := mgr(pool, okTenant, okPolicy, nil, nil)
	m.openBox = func() (*sealbox.Box, error) { return box, nil }
	return pool, m
}

// lockOrderProject is a project against forge A, as its row reads.
func lockOrderProject(t *testing.T, pool *pgxpool.Pool, slug string) store.ProjectRow {
	t.Helper()
	ctx := context.Background()
	p := seedIFProject(t, pool, slug)
	if _, _, err := store.UpdateProject(ctx, pool, p.ID, nil, lockOrderForge(lockOrderA), ""); err != nil {
		t.Fatal(err)
	}
	row, err := store.GetProjectByID(ctx, pool, p.ID)
	if err != nil || row == nil {
		t.Fatalf("project row: %v", err)
	}
	return *row
}

// within receives from c, or fails the test after 30 s.
func within[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not finish within 30 s", what)
		panic("unreachable")
	}
}

func isDeadlock(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "40P01"
}

// tokenState is the project's token ref and the count of its sealed secrets.
func tokenState(t *testing.T, pool *pgxpool.Pool, p store.ProjectRow) (ref *string, secrets int) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `SELECT
		  (SELECT token_secret FROM context_projects WHERE id = $1::uuid),
		  (SELECT count(*) FROM context_secrets WHERE scope = $2 AND name = $3)`,
		p.ID, p.Scope, "forge.token."+p.ID).Scan(&ref, &secrets)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	return ref, secrets
}

type patchResult struct {
	dropped bool
	err     error
}

// patchToB is what PATCH /api/project/{id} writes after validateForge.
func patchToB(pool *pgxpool.Pool, id string) <-chan patchResult {
	done := make(chan patchResult, 1)
	go func() {
		_, dropped, err := store.UpdateProject(context.Background(), pool, id, nil, lockOrderForge(lockOrderB), "")
		done <- patchResult{dropped, err}
	}()
	return done
}

func setToken(m *SyncManager, p store.ProjectRow, token string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.SetToken(context.Background(), p, token) }()
	return done
}

// A PATCH to another target beside two token sets of a project's first token:
// no deadlock, and no token of the old target is left behind.
//
// The first token set commits, then the PATCH and the second token set follow
// in either order. They queue behind the first one in the order they came,
// but it writes the project row, and both then lock the row's new version:
// PostgreSQL keeps no order between two sessions that move on to it, so under
// load the second token set came first in 4 of 600 rounds. The PATCH first:
// the second token set finds the target changed. The second token set first:
// the PATCH drops its token too. The refusal alone, with the order fixed, is
// TestATokenRotationAndAPatchEndWithoutADeadlock's.
func TestTwoTokenSetsAndAPatchOfOneProjectEndWithoutADeadlock(t *testing.T) {
	pool, m := lockOrderEnv(t)
	w := testdb.NewLockWatcher(t, pool)
	for i := 0; i < 5; i++ {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			p := lockOrderProject(t, pool, fmt.Sprintf("lotwo%d", i))
			release := testdb.NewProjectHold(t, pool).Hold(t, p.ID)
			first := setToken(m, p, "first-token-for-a")
			w.Wait(t, 1)
			patch := patchToB(pool, p.ID)
			w.Wait(t, 2)
			second := setToken(m, p, "second-token-for-a")
			w.Wait(t, 3)
			release()
			errFirst, pr, errSecond := within(t, "first token set", first), within(t, "PATCH", patch), within(t, "second token set", second)
			if isDeadlock(errFirst) || isDeadlock(pr.err) || isDeadlock(errSecond) {
				t.Fatalf("deadlock: first token set %v, PATCH %v, second token set %v", errFirst, pr.err, errSecond)
			}
			if errFirst != nil || pr.err != nil || !pr.dropped || (errSecond != nil && !errors.Is(errSecond, store.ErrForgeTargetChanged)) {
				t.Errorf("first token set %v, PATCH dropped %v (%v), second token set %v — want nil, a dropped token, nil (before the PATCH) or ErrForgeTargetChanged (after it)",
					errFirst, pr.dropped, pr.err, errSecond)
			}
			if ref, n := tokenState(t, pool, p); ref != nil || n != 0 {
				t.Errorf("after the three writes: token ref %v, %d sealed secret(s) — want none", ref, n)
			}
		})
	}
}

// A token rotation that queues behind a PATCH to another target: the PATCH
// drops the old token, the rotation finds the target changed. Before the
// order was one, the PATCH held the project row and waited for the secret
// row the rotation held while it waited for the project row (40P01) unless
// the PATCH had locked the secret row first.
func TestATokenRotationAndAPatchEndWithoutADeadlock(t *testing.T) {
	pool, m := lockOrderEnv(t)
	w := testdb.NewLockWatcher(t, pool)
	for i := 0; i < 5; i++ {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			p := lockOrderProject(t, pool, fmt.Sprintf("lorot%d", i))
			if err := m.SetToken(context.Background(), p, "old-token-for-a"); err != nil {
				t.Fatal(err)
			}
			release := testdb.NewProjectHold(t, pool).Hold(t, p.ID)
			patch := patchToB(pool, p.ID)
			w.Wait(t, 1)
			rotation := setToken(m, p, "rotated-token-for-a")
			w.Wait(t, 2)
			release()
			pr, errRotation := within(t, "PATCH", patch), within(t, "rotation", rotation)
			if isDeadlock(pr.err) || isDeadlock(errRotation) {
				t.Fatalf("deadlock: PATCH %v, rotation %v", pr.err, errRotation)
			}
			if pr.err != nil || !pr.dropped || !errors.Is(errRotation, store.ErrForgeTargetChanged) {
				t.Errorf("PATCH dropped %v (%v), rotation %v — want a dropped token and ErrForgeTargetChanged", pr.dropped, pr.err, errRotation)
			}
			if ref, n := tokenState(t, pool, p); ref != nil || n != 0 {
				t.Errorf("after the PATCH and the rotation: token ref %v, %d sealed secret(s) — want none", ref, n)
			}
		})
	}
}

// A project delete that queues behind the token set of the project's first
// token drains that token's sealed secret with the project.
func TestADeleteBehindATokenSetLeavesNoSecret(t *testing.T) {
	pool, m := lockOrderEnv(t)
	w := testdb.NewLockWatcher(t, pool)
	p := lockOrderProject(t, pool, "lodel")
	release := testdb.NewProjectHold(t, pool).Hold(t, p.ID)
	set := setToken(m, p, "token-for-a")
	w.Wait(t, 1)
	deleted := make(chan error, 1)
	go func() {
		_, err := store.DeleteProject(context.Background(), pool, p.ID)
		deleted <- err
	}()
	w.Wait(t, 2)
	release()
	errSet, errDelete := within(t, "token set", set), within(t, "delete", (<-chan error)(deleted))
	if errSet != nil || errDelete != nil {
		t.Fatalf("token set %v, delete %v — want both done", errSet, errDelete)
	}
	got, err := store.GetProjectByID(context.Background(), pool, p.ID)
	if err != nil || got != nil {
		t.Fatalf("project after the delete: %v %v, want none", got, err)
	}
	if _, n := tokenState(t, pool, p); n != 0 {
		t.Errorf("sealed secrets of the deleted project: %d, want 0", n)
	}
}

// A tenant delete whose key step runs while a tenant-admin writer of one of
// the tenant's projects waits for the project row: the writer holds its
// key's gate (holdRequestKey, taken before the project row), so the key step
// waits for it and the delete runs after it. Without the gate the writer
// waited for the project row with nothing held, the key step's foreign-key
// SET NULL took the token's secret row and then waited for the project row,
// and the writer, given the project row, waited for that secret row — a
// deadlock on an install whose triggers fire for the secrets first (the test
// database's order).
func TestATenantDeleteWaitsForATenantAdminWriterOfItsProject(t *testing.T) {
	pool, m := lockOrderEnv(t)
	w := testdb.NewLockWatcher(t, pool)
	ctx := context.Background()
	writers := map[string]func(ctx context.Context, p store.ProjectRow) error{
		"token rotation": func(ctx context.Context, p store.ProjectRow) error {
			return m.SetToken(ctx, p, "rotated-token-for-a")
		},
		"PATCH that drops the token": func(ctx context.Context, p store.ProjectRow) error {
			_, _, err := store.UpdateProject(ctx, pool, p.ID, nil, lockOrderForge(lockOrderB), "")
			return err
		},
		"project delete": func(ctx context.Context, p store.ProjectRow) error {
			_, err := store.DeleteProject(ctx, pool, p.ID)
			return err
		},
	}
	n := 0
	for name, write := range writers {
		n++
		t.Run(name, func(t *testing.T) {
			p := lockOrderProject(t, pool, fmt.Sprintf("lokey%d", n))
			// The project's creator is a key of its tenant, the key the
			// tenant-admin writer authenticated with; its token is set.
			wctx, row := createdBy(t, pool, m, p, fmt.Sprintf("lokey%d-admin", n), p.Scope, p.TenantID)

			release := testdb.NewProjectHold(t, pool).Hold(t, p.ID)
			written := make(chan error, 1)
			go func() { written <- write(wctx, row) }()
			w.Wait(t, 1)
			pruned := make(chan error, 1)
			w.StartDelete(t, func() { pruned <- store.PruneTenant(ctx, pool, p.TenantID, store.APIStamp("", "lock-order")) })
			release()
			errWrite, errPrune := within(t, "writer", (<-chan error)(written)), within(t, "tenant delete", (<-chan error)(pruned))
			if isDeadlock(errWrite) || isDeadlock(errPrune) {
				t.Fatalf("deadlock: writer %v, tenant delete %v", errWrite, errPrune)
			}
			if errWrite != nil || errPrune != nil {
				t.Errorf("writer %v, tenant delete %v — want both done", errWrite, errPrune)
			}
			var projects, secrets int
			if err := pool.QueryRow(ctx, `SELECT
				  (SELECT count(*) FROM context_projects WHERE id = $1::uuid),
				  (SELECT count(*) FROM context_secrets WHERE scope = $2)`, p.ID, p.Scope).Scan(&projects, &secrets); err != nil {
				t.Fatal(err)
			}
			if projects != 0 || secrets != 0 {
				t.Errorf("after the tenant delete: %d project(s), %d secret(s) in its scope — want none", projects, secrets)
			}
		})
	}
}
