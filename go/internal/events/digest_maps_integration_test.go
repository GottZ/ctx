//go:build integration

// Issue #525, whose the row of a topic map is: a map moved by hand is an
// ordinary block, and a map another digest wrote over fewer scopes is written
// again by the background digest.
//
//	go test -tags=integration ./internal/events/ -run 'TestDigestMap' -count=1 -v
package events

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/digest"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// period is one debounce of the ticker: the digest runs if it is pending, and
// the notifications of what it wrote arrive after its end.
func (f *selfFixture) period(t *testing.T) {
	t.Helper()
	f.debouncePassed()
	f.s.digestTick(context.Background())
	f.flush(t)
}

func (f *selfFixture) mapID(t *testing.T, scope string) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(), `SELECT id::text FROM context_blocks
		WHERE category = 'index' AND title = $1 AND scope = $2 AND NOT is_archived`, "topic-map-"+scope, scope).Scan(&id); err != nil {
		t.Fatalf("no topic-map-%s: %v", scope, err)
	}
	return id
}

// TestDigestMapMovedByHandIsAnOrdinaryBlock: the topic map of a scope is moved
// to another scope of the read window. The scope it left gets a map again, and
// a later edit of the moved block is a write the digest reads. RED before:
// the block's id stayed the map's for the life of the process, and neither the
// move nor the edit started the digest.
func TestDigestMapMovedByHandIsAnOrdinaryBlock(t *testing.T) {
	f := newSelfFixture(t)
	ctx := context.Background()
	update := func(id string, data store.UpdateBlockData) {
		t.Helper()
		if _, _, err := store.UpdateBlock(ctx, f.pool, id, data, []string{"private", "t525"}); err != nil {
			t.Fatalf("update the block of the map: %v", err)
		}
		f.flush(t)
	}
	f.write(t, f.scope, "a source block")
	f.flush(t)
	f.period(t)
	f.period(t) // decides the notification of the map's own write
	moved := f.mapID(t, f.scope)

	other := "t525"
	update(moved, store.UpdateBlockData{Scope: &other})
	f.period(t) // finds the block to be no map
	if got := f.runs(); got != 1 {
		t.Errorf("the digest ran in the tick that found the move (%d runs), not a debounce after it", got)
	}
	f.period(t)
	if again := f.mapID(t, f.scope); again == moved {
		t.Fatal("fixture: the block did not move")
	}
	if got := f.runs(); got != 2 {
		t.Fatalf("%d runs for a write and a move, want 2", got)
	}

	title := "a block that was a map"
	update(moved, store.UpdateBlockData{Title: &title})
	f.period(t)
	if !strings.Contains(f.mapText(t, f.scope), title) {
		t.Errorf("the map does not list the new title of the block that was moved out of its row:\n%s", f.mapText(t, f.scope))
	}
	for range 3 {
		f.period(t)
	}
	if got := f.runs(); got != 3 {
		t.Errorf("%d runs for a write, a move and an edit, want 3", got)
	}
}

// TestDigestMapNotifiedAgainWhileItIsReadStaysOpen: a notification that names
// a map while the tick reads the block is not settled by that read, which can
// have seen the block before the write the notification is of.
func TestDigestMapNotifiedAgainWhileItIsReadStaysOpen(t *testing.T) {
	f := newSelfFixture(t)
	ctx := context.Background()
	f.write(t, f.scope, "a source block")
	f.flush(t)
	f.period(t)
	id := f.mapID(t, f.scope)
	open := func() bool {
		f.s.mu.Lock()
		defer f.s.mu.Unlock()
		return !f.s.digestMaps[id].notified.IsZero()
	}
	f.s.settleDigestMaps(ctx)
	if open() {
		t.Fatal("fixture: the notification of the map's own write is not settled")
	}

	f.s.NotifyBlockWrite(id)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE context_blocks IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.s.settleDigestMaps(ctx)
	}()
	testdb.WaitBlockedBy(t, f.pool, tx.Conn().PgConn().PID(), done, "the read of the map", "")
	time.Sleep(time.Millisecond) // a later time than the first notification's
	f.s.NotifyBlockWrite(id)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if !open() {
		t.Error("the second notification was settled by a read that began before it")
	}
}

// TestDigestMapOfFewerScopesIsWrittenAgain: a digest outside the background
// one (POST /api/digest with a key that reads fewer scopes than the tenant)
// writes the topic map over its own window. The background digest writes its
// map again after the debounce; one over the same scopes starts nothing. RED
// before: the notification of that write names the map and counted as the
// digest's own, so the shorter map stood until the next block was written.
func TestDigestMapOfFewerScopesIsWrittenAgain(t *testing.T) {
	f := newSelfFixture(t)
	ctx := context.Background()
	f.write(t, f.scope, "a source block")
	f.write(t, "t525", "a block of the other scope")
	f.flush(t)
	f.period(t)

	digestOver := func(window ...string) {
		t.Helper()
		res, err := digest.RunDigest(ctx, f.pool, f.s.blocktypes, digest.ModeFull, "", f.scope, f.scope, window)
		if err != nil {
			t.Fatal(err)
		}
		// The route's report to the scheduler; an interface only so that this
		// file builds where the scheduler does not take one.
		if s, ok := any(f.s).(interface {
			DigestMapWritten(id string, window []string)
		}); ok {
			s.DigestMapWritten(res.MapID, window)
		}
		f.flush(t)
	}

	digestOver("t525", "private") // the background digest's window, in another order
	f.period(t)
	if got := f.runs(); got != 1 {
		t.Fatalf("a digest over the same scopes ran the background digest (%d runs, want 1)", got)
	}

	digestOver("private")
	if strings.Contains(f.mapText(t, f.scope), "a block of the other scope") {
		t.Fatal("fixture: the map over one scope lists a block of the other")
	}
	for range 3 {
		f.period(t)
	}
	if !strings.Contains(f.mapText(t, f.scope), "a block of the other scope") {
		t.Error("the map over fewer scopes still stands after three debounce periods")
	}
	if got := f.runs(); got != 2 {
		t.Errorf("%d runs, want 2: one for the first write, one for the shorter map", got)
	}
}
