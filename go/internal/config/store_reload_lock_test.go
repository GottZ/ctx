package config

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestLockReloadGivesUpWithItsContext (issue #660, point 5): a reload that
// waits for another one ends with its context and holds no lock afterwards;
// the holder's release lets the next reload in.
func TestLockReloadGivesUpWithItsContext(t *testing.T) {
	s := NewStore(&Config{})
	unlock, err := s.LockReload(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if u, err := s.LockReload(ctx); !errors.Is(err, context.DeadlineExceeded) || u != nil {
		t.Fatalf("LockReload while held, context ending = %v, %v; want no release, context.DeadlineExceeded", u != nil, err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the wait ended %s after its context's 50 ms", took)
	}

	unlock()
	done := make(chan func(), 1)
	go func() {
		u, err := s.LockReload(context.Background())
		if err != nil {
			t.Error(err)
		}
		done <- u
	}()
	select {
	case u := <-done:
		if u != nil {
			u()
		}
	case <-time.After(5 * time.Second):
		t.Fatal("after the release the next reload did not get the lock: the waiter that gave up took it")
	}
}

// TestLockReloadOfAStoreNotBuiltByNewStore: the lock it replaces, a
// sync.Mutex, was usable as a zero value; a Store literal takes the lock too
// instead of waiting on a channel that was never made.
func TestLockReloadOfAStoreNotBuiltByNewStore(t *testing.T) {
	var s Store
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	unlock, err := s.LockReload(ctx)
	if err != nil {
		t.Fatalf("LockReload of a zero Store = %v, want the lock", err)
	}
	unlock()
	if unlock, err = s.LockReload(ctx); err != nil {
		t.Fatalf("LockReload after the release = %v, want the lock", err)
	}
	unlock()
}
