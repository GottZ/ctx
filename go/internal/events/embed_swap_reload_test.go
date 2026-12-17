package events

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/store"
)

// heldLoad is a pool source whose load waits until the test lets it go, and
// records whether a load ran on a context that was already done.
type heldLoad struct {
	entered  chan struct{}
	release  chan struct{}
	calls    atomic.Int32
	mu       sync.Mutex
	canceled int
}

func (h *heldLoad) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	h.calls.Add(1)
	if ctx.Err() != nil {
		h.mu.Lock()
		h.canceled++
		h.mu.Unlock()
	}
	h.entered <- struct{}{}
	<-h.release
	return nil, errors.New("held load: no rows in this test")
}

func (h *heldLoad) waitCalls(t *testing.T, want int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for h.calls.Load() < want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := h.calls.Load(); got != want {
		t.Fatalf("loads = %d, want %d", got, want)
	}
}

// returnsAtOnce runs f and fails when it does not return within a second.
func returnsAtOnce(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("%s did not return at once — the refused writer waited for the pool reload", what)
	}
}

// TestReloadAfterSpaceMovedLeavesItToTheReloadInFlight (harrier W1d, review
// F5 and N1): in the window after a swap every write chosen from the stale
// snapshot is refused, and Pool.Reload queues reloads one behind the other.
// The refused writer never waits for the reload; a refusal while a reload of
// the same pool is in flight marks one more reload instead of queueing its
// own, so a reload that read before a second swap is followed by one that
// reads after it; and the reload does not end with the request that caused
// it.
func TestReloadAfterSpaceMovedLeavesItToTheReloadInFlight(t *testing.T) {
	src := &heldLoad{entered: make(chan struct{}, 8), release: make(chan struct{}, 8)}
	bp := backends.NewPool(src, nil)

	// The first refusal's request goes away at once: its reload goes on.
	reqCtx, cancel := context.WithCancel(context.Background())
	returnsAtOnce(t, "the first refusal", func() {
		ReloadAfterSpaceMoved(reqCtx, bp, "test", "block-1", store.ErrServingSpaceMoved)
	})
	cancel()
	<-src.entered

	// Two refusals during the reload in flight return at once and mark one
	// more reload between them.
	for _, b := range []string{"block-2", "block-3"} {
		returnsAtOnce(t, "a refusal during the reload in flight", func() {
			ReloadAfterSpaceMoved(context.Background(), bp, "test", b, store.ErrServingSpaceMoved)
		})
	}
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("loads while the first is held = %d, want 1", n)
	}
	src.release <- struct{}{}
	<-src.entered // the reload the refusals of block-2 and block-3 marked
	src.release <- struct{}{}
	src.waitCalls(t, 2)

	// The next refusal reloads again (a new drain, or the end of this one
	// that sees its mark).
	returnsAtOnce(t, "the next refusal", func() {
		ReloadAfterSpaceMoved(context.Background(), bp, "test", "block-4", store.ErrServingSpaceMoved)
	})
	<-src.entered
	src.release <- struct{}{}
	src.waitCalls(t, 3)

	src.mu.Lock()
	defer src.mu.Unlock()
	if src.canceled != 0 {
		t.Fatalf("%d load(s) ran on the context of a request that had gone away — the instance's reload ended with it", src.canceled)
	}
}
