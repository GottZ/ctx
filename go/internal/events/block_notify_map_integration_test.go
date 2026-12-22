//go:build integration

// Issue #525: ctx_block_write says whether a write can change a line of a topic
// map, and the background digest counts no other write.
//
//	go test -tags=integration ./internal/events/ -run TestBlockNotificationNamesMapWrites -count=1 -v
package events

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestBlockNotificationNamesMapWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `LISTEN ctx_block_write`); err != nil {
		t.Fatal(err)
	}
	var id string
	write := func(content string) {
		t.Helper()
		b, err := store.UpsertBlock(ctx, pool, "learnings", "a title", content, nil, nil, "nm", true, store.SensitivityWrite{}, "knowledge")
		if err != nil {
			t.Fatal(err)
		}
		id = b.ID
	}
	exec := func(sql string) func() {
		return func() {
			t.Helper()
			if _, err := pool.Exec(ctx, sql, id); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
		}
	}
	for _, step := range []struct {
		what string
		do   func()
		maps bool
	}{
		{"a first store", func() { write("one") }, true},
		{"a store of another content", func() { write("two") }, false},
		{"a stamp of the dream", exec(`UPDATE context_blocks SET dream_checked_at = now() WHERE id = $1`), false},
		{"an embedding", exec(`UPDATE context_blocks SET embedding = array_fill(0.1::real, ARRAY[1024])::vector WHERE id = $1`), false},
		{"a verdict of the guard", exec(`UPDATE context_blocks SET metadata = '{"guard_checked_at": "x"}', guard_status = 'active' WHERE id = $1`), false},
		{"a title written as it is", exec(`UPDATE context_blocks SET title = title WHERE id = $1`), false},
		{"another title", exec(`UPDATE context_blocks SET title = 'b title' WHERE id = $1`), true},
		{"another category", exec(`UPDATE context_blocks SET category = 'decisions' WHERE id = $1`), true},
		{"another scope", exec(`UPDATE context_blocks SET scope = 'nm2' WHERE id = $1`), true},
		{"another type", exec(`UPDATE context_blocks SET type_name = 'reference' WHERE id = $1`), true},
		{"archived", exec(`UPDATE context_blocks SET is_archived = true WHERE id = $1`), true},
		{"restored", exec(`UPDATE context_blocks SET is_archived = false WHERE id = $1`), true},
	} {
		step.do()
		s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
		h := &WriteHandler{scheduler: s}
		// A store may notify twice (its own statement and the invalidation of the
		// vector); the last notification of the step ends it.
		if _, err := pool.Exec(ctx, `SELECT pg_notify('ctx_block_write', '{"id": "end", "op": "UPDATE", "map": false}')`); err != nil {
			t.Fatal(err)
		}
		for n := 0; ; n++ {
			wait, cancel := context.WithTimeout(ctx, gateWait)
			note, err := conn.Conn().WaitForNotification(wait)
			cancel()
			if err != nil {
				t.Fatalf("%s: %v", step.what, err)
			}
			if err := h.HandleNotification(ctx, note, nil); err != nil {
				t.Fatal(err)
			}
			if note.Payload == `{"id": "end", "op": "UPDATE", "map": false}` {
				if n == 0 {
					t.Errorf("%s: no notification", step.what)
				}
				break
			}
		}
		s.mu.Lock()
		guard, digest, at := s.guardPending, s.digestPending, s.lastWriteAt
		s.mu.Unlock()
		if !guard {
			t.Errorf("%s: the guard is not scheduled", step.what)
		}
		if digest != step.maps || at.IsZero() == step.maps {
			t.Errorf("%s: the digest is scheduled: %v, its debounce moved: %v; want %v", step.what, digest, !at.IsZero(), step.maps)
		}
	}
	// A database before 210 names no map: every write counts, as before.
	s := NewScheduler(pool, config.NewStore(&config.Config{}), backends.NewPool(nil, nil), StartupConfig{})
	if _, err := pool.Exec(ctx, `SELECT pg_notify('ctx_block_write', '{"id": "x", "op": "UPDATE"}')`); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	note, err := conn.Conn().WaitForNotification(wait)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&WriteHandler{scheduler: s}).HandleNotification(ctx, note, nil); err != nil {
		t.Fatal(err)
	}
	if !digestPending(s) {
		t.Error("a notification without the field does not count as a write")
	}
}
