// Package sharedbuild runs one build for every caller that asks for it at the
// same time, on a context that no caller ends.
//
// golang.org/x/sync/singleflight runs the build in the first caller, so a
// build that takes that caller's context ends with it: a request whose client
// leaves, or whose answer has run out of time, fails the build for everyone
// who waits. The tenant generations of config.Store and blocktype.Registry
// answer a failed build with the base generation, so a write that waited
// would be stored under the base's default sensitivity.
//
// Here a build runs to its end, also when all its callers have left: what it
// builds is kept for the callers after them. Ended with its last caller, a
// build that takes longer than each of them waits would start over with every
// call and never be kept. It is for a build that only reads and ends by
// itself. No more work goes on without a caller than the one build that runs
// under a key: whoever asks meanwhile joins it, and a caller that has already
// ended starts none.
package sharedbuild

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
)

// Group shares builds by key. The zero value is ready to use.
type Group[T any] struct {
	mu     sync.Mutex
	builds map[string]*running[T]
}

type running[T any] struct {
	done chan struct{} // closed once the fields below are final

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
// nor its cancellation. When ctx ends first, Do returns ctx.Err() and leaves
// the build to run to its end. A panic of the build is logged, since its
// callers may have left, and raised in every caller that waits.
func (g *Group[T]) Do(ctx context.Context, key string, build func(context.Context) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	g.mu.Lock()
	b, ok := g.builds[key]
	if !ok {
		b = &running[T]{done: make(chan struct{})}
		if g.builds == nil {
			g.builds = make(map[string]*running[T])
		}
		g.builds[key] = b
		go g.run(context.WithoutCancel(ctx), key, b, build)
	}
	g.mu.Unlock()

	select {
	case <-b.done:
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	if b.panicked != nil {
		panic(b.panicked)
	}
	return b.val, b.err
}

func (g *Group[T]) run(ctx context.Context, key string, b *running[T], build func(context.Context) (T, error)) {
	b.err = errExited
	defer func() {
		if p := recover(); p != nil {
			b.panicked = &Panic{Value: p, Stack: debug.Stack()}
			slog.Error("sharedbuild: build panicked", "key", key, "panic", p, "stack", string(b.panicked.Stack))
		}
		g.mu.Lock()
		delete(g.builds, key)
		g.mu.Unlock()
		close(b.done)
	}()
	b.val, b.err = build(ctx)
}
