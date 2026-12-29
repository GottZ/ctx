//go:build integration

// Issue #369, point 5: a block batch beside a mover that takes the update
// item's block to and fro between scopes. A run that misses the block handed
// the next one only the scope it had found the block in, not the one it had
// read and locked itself, and nothing at all when it found the block back in
// a scope it held; the next run reads the block's scope anew. So three runs in
// a row could each hold one lock of the two, and the batch ended in
// ErrWriteConflict: 14 of 15 000 calls in TestBatchUpdateItemBesideAMover on
// two cores.
//
// Each move goes in where the batch cannot see it yet: before the read of the
// block's scope or after it, or between the missed lock and its diagnosis.
// A stage names the first statement of its kind after the one before; a move
// before a run's scope locks waits for its first, so that the batch holds none
// yet. The batch is through before the last moves of a case are due.
package store_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestBatchUpdateOutrunByAMover(t *testing.T) {
	read := func(sql string) bool {
		return strings.Contains(sql, "SELECT id::text, scope, category, title FROM context_blocks") && strings.Contains(sql, "id = ANY(")
	}
	lock := func(sql string) bool {
		return strings.Contains(sql, "pg_advisory_xact_lock(hashtext('ctx:supersedes:'")
	}
	diagnosis := func(sql string) bool {
		return strings.Contains(sql, "SELECT scope, ") && strings.Contains(sql, "updated_at FROM context_blocks")
	}
	chain := func(sql string) bool { return strings.Contains(sql, "WITH RECURSIVE up(id, scope, parent_id)") }
	const a, b, c = "outrun-a", "outrun-b", "outrun-c"
	type move struct {
		at func(sql string) bool
		to string // "": the batch only passes here
	}
	for _, tc := range []struct {
		name  string
		child bool // a second item, under a parent whose own parent lives in a third scope
		moves []move
	}{
		{"between two scopes", false, []move{{lock, b}, {lock, a}, {diagnosis, b}, {lock, a}}},
		{"back in the scope it was read in", false, []move{{lock, b}, {diagnosis, a}, {lock, b}, {diagnosis, a}, {lock, b}}},
		{"between three scopes", false, []move{{lock, b}, {read, c}, {lock, a}, {read, ""}, {lock, c}}},
		{"after a run for a parent's chain", true, []move{{chain, ""}, {read, b}, {lock, a}, {read, ""}, {lock, b}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newP547Fixture(t)
			ctx := testdb.HangGuard(t)
			target := f.block(t, a, "outrun")
			title := "renamed by the batch"
			items := []store.BatchUpsert{{Update: &store.BatchUpdate{ID: target, Data: store.UpdateBlockData{Title: &title}, WriteScopes: []string{a, b, c}}}}
			if tc.child {
				top := f.block(t, "outrun-top", "outrun top")
				items = append(items, store.BatchUpsert{Category: "learnings", Title: "outrun child", Content: "a child", Scope: "outrun-p", ScopeExplicit: true,
					ParentID: f.c547Moved(t, "outrun-top", "outrun-p", "outrun parent", top)})
			}
			match := make([]func(string) bool, len(tc.moves))
			for i, m := range tc.moves {
				match[i] = m.at
			}
			h := newStagedHold(match...)
			cfg, err := pgxpool.ParseConfig(f.dsn)
			if err != nil {
				t.Fatal(err)
			}
			cfg.ConnConfig.Tracer = h
			bp, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(bp.Close)

			done := make(chan error, 1)
			go func() {
				_, err := store.UpsertBlocks(ctx, bp, items, "", f.set, nil)
				done <- err
			}()
			for i, m := range tc.moves {
				select {
				case <-h.held[i]:
				case err = <-done:
					done <- err
				case <-time.After(testdb.CommitHoldBound):
					t.Fatalf("the batch did not reach stage %d", i)
				}
				if len(done) > 0 {
					t.Logf("the batch ended before stage %d", i)
					break
				}
				if m.to != "" {
					if _, _, err := store.UpdateBlock(ctx, f.pool, target, store.UpdateBlockData{Scope: &m.to}, []string{a, b, c}); err != nil {
						t.Fatalf("stage %d, move to %s: %v", i, m.to, err)
					}
				}
				close(h.release[i])
			}
			if err := <-done; err != nil {
				t.Fatalf("a batch beside a mover between two scopes: %v — want it through", err)
			}
			var got string
			if err := f.pool.QueryRow(ctx, `SELECT title FROM context_blocks WHERE id = $1::uuid`, target).Scan(&got); err != nil || got != title {
				t.Errorf("the update item was not written: title %q (%v)", got, err)
			}
		})
	}
}

// TestBatchUpdateBesideAMoverAndALostScope: the scopes a run hands on are locks,
// not places the batch writes into. The key loses the scope the block has just
// left; the batch writes the block in the scope the key kept (issue #593,
// point 3), and refuses it when the block is back in the lost one by the time
// it is locked, although the read before the locks found it in the other.
func TestBatchUpdateBesideAMoverAndALostScope(t *testing.T) {
	for _, tc := range []struct {
		name string
		back bool
	}{{"the block stays in the scope the key kept", false}, {"the block is back in the lost scope", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newP547Fixture(t)
			ctx := testdb.HangGuard(t)
			_, scopes, _ := pruneWritersTenant(t, f, "outrunlost", 2)
			lost, kept := scopes[0], scopes[1]
			target := f.block(t, lost, "outrun lost")
			_, raw, err := store.MintKeyWithQuota(ctx, f.pool, "outrunlost", "private", []string{"private", lost, kept}, scopes, store.DefaultTenantID, "member",
				auth.ScopeNarrowingOptional, nil, store.AuditStamp{})
			if err != nil {
				t.Fatal(err)
			}
			rctx, ar := gateAuth(t, f.pool, raw)
			lock := func(sql string) bool {
				return strings.Contains(sql, "pg_advisory_xact_lock(hashtext('ctx:supersedes:'")
			}
			h := newStagedHold(lock, func(sql string) bool {
				return strings.Contains(sql, "SELECT scope, ") && strings.Contains(sql, "updated_at FROM context_blocks")
			}, lock)
			cfg, err := pgxpool.ParseConfig(f.dsn)
			if err != nil {
				t.Fatal(err)
			}
			cfg.ConnConfig.Tracer = h
			bp, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(bp.Close)
			move := func(to string) {
				t.Helper()
				if _, _, err := store.UpdateBlock(ctx, f.pool, target, store.UpdateBlockData{Scope: &to}, scopes); err != nil {
					t.Fatalf("move to %s: %v", to, err)
				}
			}

			title := "renamed by the batch"
			done := make(chan error, 1)
			go func() {
				_, err := store.UpsertBlocks(rctx, bp, []store.BatchUpsert{{Update: &store.BatchUpdate{ID: target, Data: store.UpdateBlockData{Title: &title}, WriteScopes: scopes}}}, "", f.set, nil)
				done <- err
			}()
			h.wait(t, 0, done)
			move(kept)
			close(h.release[0])
			h.wait(t, 1, done)
			if _, err := f.pool.Exec(ctx, `UPDATE context_api_keys SET allowed_scopes = array_remove(allowed_scopes, $2), write_scopes = array_remove(write_scopes, $2) WHERE id = $1::uuid`, ar.ApiKeyID, lost); err != nil {
				t.Fatal(err)
			}
			close(h.release[1])
			h.wait(t, 2, done)
			if tc.back {
				move(lost)
			}
			close(h.release[2])
			err = <-done

			var got string
			if qerr := f.pool.QueryRow(ctx, `SELECT title FROM context_blocks WHERE id = $1::uuid`, target).Scan(&got); qerr != nil {
				t.Fatal(qerr)
			}
			if !tc.back && (err != nil || got != title) {
				t.Errorf("a batch into the scope its key kept: %v, title %q — want it written", err, got)
			}
			if tc.back && (!errors.Is(err, store.ErrRequestKeyGone) || got == title) {
				t.Errorf("a batch into the scope its key lost: %v, title %q — want ErrRequestKeyGone and nothing written", err, got)
			}
		})
	}
}
