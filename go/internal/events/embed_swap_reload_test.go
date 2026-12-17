package events

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
)

// heldLoad is a pool source whose load waits until the test lets it go.
type heldLoad struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (h *heldLoad) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	h.calls.Add(1)
	h.entered <- struct{}{}
	select {
	case <-h.release:
	case <-ctx.Done():
	}
	return nil, errors.New("held load: no rows in this test")
}

// TestReloadAfterSpaceMovedLeavesItToTheReloadInFlight (harrier W1d, review
// F5): in the window after a swap every write chosen from the stale snapshot
// is refused, and Pool.Reload queues reloads one behind the other. A refusal
// while a reload of the same pool is in flight returns at once instead of
// waiting for it and then reloading again; the next refusal after it reloads.
func TestReloadAfterSpaceMovedLeavesItToTheReloadInFlight(t *testing.T) {
	ctx := context.Background()
	src := &heldLoad{entered: make(chan struct{}, 4), release: make(chan struct{})}
	bp := backends.NewPool(src, nil)

	first := make(chan struct{})
	go func() {
		ReloadAfterSpaceMoved(ctx, bp, "test", "block-1", store.ErrServingSpaceMoved)
		close(first)
	}()
	select {
	case <-src.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first refusal did not reload")
	}

	second := make(chan struct{})
	go func() {
		ReloadAfterSpaceMoved(ctx, bp, "test", "block-2", store.ErrServingSpaceMoved)
		close(second)
	}()
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		close(src.release)
		t.Fatal("a refusal during the reload in flight waited for it (and would reload once more after it)")
	}
	close(src.release)
	<-first
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("loads during one reload in flight = %d, want 1", n)
	}

	ReloadAfterSpaceMoved(ctx, bp, "test", "block-3", store.ErrServingSpaceMoved)
	if n := src.calls.Load(); n != 2 {
		t.Fatalf("loads after the reload ended = %d, want 2 (the next refusal reloads again)", n)
	}
}
