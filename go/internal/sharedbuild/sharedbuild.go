// Package sharedbuild runs one build for every caller that asks for it at the
// same time, on a context that no single caller ends.
//
// golang.org/x/sync/singleflight runs the build in the first caller, so a
// build that takes that caller's context ends with it: a request whose client
// leaves, or whose answer has run out of time, fails the build for everyone
// who waits. The tenant generations of config.Store and blocktype.Registry
// answer a failed build with the base generation, so a write that waited
// would be stored under the base's default sensitivity. Here a caller whose
// own context ends stops waiting at once, and the build goes on for the others.
//
// It goes on for Linger when the last caller has left as well, because what it
// builds is kept for the callers after them: ended at once, a build that takes
// longer than each caller waits would start over with every call and never be
// kept. It does not go on for ever. A build that hangs, at a lock say, holds a
// connection of the pool, and there is one build per key: without an end, as
// many as the pool has connections would keep everyone else out for as long as
// the lock stands.
package sharedbuild

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"
)

// Linger is how long a build goes on for a caller that has left, counted from
// its leaving. The number is that of config.Store.SnapshotForTenantResolved,
// which let a build run without its caller before, for 5 s from the call
// (issue #372).
const Linger = 5 * time.Second

// Group shares builds by key. The zero value is ready to use.
type Group[T any] struct {
	mu     sync.Mutex
	builds map[string]*running[T]
}

type running[T any] struct {
	callers int // those waiting and those that left within Linger; guarded by Group.mu
	cancel  context.CancelFunc
	done    chan struct{} // closed once the fields below are final

	val      T
	err      error
	panicked *Panic
}

// Panic is what a caller of Do panics with when the build panicked: the
// build's value and the stack it panicked on.
type Panic struct {
	Value any
	Stack []byte
}

func (p *Panic) Error() string { return fmt.Sprintf("%v\n\n%s", p.Value, p.Stack) }

// errExited answers a build that ended its goroutine without returning.
var errExited = errors.New("sharedbuild: the build ended without a result")

// Do returns the result of the build that runs under key, and starts build
// when none does. The build runs on a goroutine and a context of its own,
// which carries the values of the ctx that started it, neither its deadline
// nor its cancellation, and ends Linger after its last caller has left. When
// ctx ends first, Do returns ctx.Err() and leaves the build to the others; a
// ctx that has ended already starts none. A panic of the build is raised in
// every caller.
func (g *Group[T]) Do(ctx context.Context, key string, build func(context.Context) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	g.mu.Lock()
	b, ok := g.builds[key]
	if !ok {
		buildCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		b = &running[T]{cancel: cancel, done: make(chan struct{})}
		if g.builds == nil {
			g.builds = make(map[string]*running[T])
		}
		g.builds[key] = b
		go g.run(buildCtx, key, b, build)
	}
	b.callers++
	g.mu.Unlock()

	select {
	case <-b.done:
	case <-ctx.Done():
		time.AfterFunc(Linger, func() { g.leave(key, b) })
		return zero, ctx.Err()
	}
	if b.panicked != nil {
		panic(b.panicked)
	}
	return b.val, b.err
}

// leave takes one caller off b, Linger after it left; the last one ends the
// build. An ended build
// takes no more callers: the next one starts its own.
func (g *Group[T]) leave(key string, b *running[T]) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if b.callers--; b.callers == 0 {
		g.forget(key, b)
		b.cancel()
	}
}

func (g *Group[T]) run(ctx context.Context, key string, b *running[T], build func(context.Context) (T, error)) {
	b.err = errExited
	defer func() {
		if p := recover(); p != nil {
			b.panicked = &Panic{Value: p, Stack: debug.Stack()}
			// Logged here as well: its callers may all have left.
			slog.Error("sharedbuild: build panicked", "key", key, "panic", p, "stack", string(b.panicked.Stack))
		}
		g.mu.Lock()
		g.forget(key, b)
		g.mu.Unlock()
		b.cancel()
		close(b.done)
	}()
	b.val, b.err = build(ctx)
}

// forget takes b out of the map unless a later build has its key. Caller
// holds the mutex.
func (g *Group[T]) forget(key string, b *running[T]) {
	if g.builds[key] == b {
		delete(g.builds, key)
	}
}
