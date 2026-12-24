package sharedbuild

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// answer is what one Do returned.
type answer struct {
	val int
	err error
}

// ask runs Do on a goroutine of its own, as a request does.
func ask(ctx context.Context, g *Group[int], build func(context.Context) (int, error)) <-chan answer {
	out := make(chan answer, 1)
	go func() {
		v, err := g.Do(ctx, "k", build)
		out <- answer{v, err}
	}()
	return out
}

// TestBuildOutlivesTheCallerThatStartedIt: the first caller leaves, the build
// runs on and answers the caller that joined it; the one that left has its
// own context's error at once.
func TestBuildOutlivesTheCallerThatStartedIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g Group[int]
		var builds atomic.Int32
		release := make(chan struct{})
		build := func(ctx context.Context) (int, error) {
			builds.Add(1)
			select {
			case <-release:
				return 7, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		first, leave := context.WithTimeout(context.Background(), time.Second)
		defer leave()
		a := ask(first, &g, build)
		synctest.Wait()
		b := ask(context.Background(), &g, build)
		synctest.Wait()

		if got := <-a; !errors.Is(got.err, context.DeadlineExceeded) { // the bubble's clock runs to the deadline
			t.Fatalf("the caller that left got %+v, want its own deadline", got)
		}
		synctest.Wait()
		select {
		case got := <-b:
			t.Fatalf("the build ended with the caller that started it: %+v", got)
		default:
		}
		close(release)
		if got := <-b; got != (answer{7, nil}) {
			t.Errorf("the caller that joined got %+v, want 7", got)
		}
		if n := builds.Load(); n != 1 {
			t.Errorf("%d builds, want 1", n)
		}
	})
}

// TestBuildLingers: the only caller leaves, and the build goes on. A caller
// that comes meanwhile joins it instead of starting over.
func TestBuildLingers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g Group[int]
		var builds atomic.Int32
		build := func(ctx context.Context) (int, error) {
			builds.Add(1)
			select {
			case <-time.After(Linger - time.Second):
				return 7, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		alone, leave := context.WithTimeout(context.Background(), time.Second)
		defer leave()
		if got := <-ask(alone, &g, build); !errors.Is(got.err, context.DeadlineExceeded) {
			t.Errorf("the caller that left got %+v, want its own deadline", got)
		}
		if got := <-ask(context.Background(), &g, build); got != (answer{7, nil}) || builds.Load() != 1 {
			t.Errorf("the next caller got %+v after %d builds, want 7 from the one build", got, builds.Load())
		}
	})
}

// TestEndedCallerStartsNoBuild: nobody would wait for it.
func TestEndedCallerStartsNoBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g Group[int]
		ended, end := context.WithCancel(context.Background())
		end()
		builds := 0
		_, err := g.Do(ended, "k", func(context.Context) (int, error) { builds++; return 0, nil })
		synctest.Wait()
		if !errors.Is(err, context.Canceled) || builds != 0 {
			t.Errorf("Do = %v after %d builds, want the caller's cancellation and no build", err, builds)
		}
	})
}

// TestBuildEndsAfterItsLastCaller: a build nobody waits for ends Linger after
// its last caller has left, and the next caller starts one of its own instead
// of joining the ended one.
func TestBuildEndsAfterItsLastCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g Group[int]
		ended := make(chan struct{})
		drain := make(chan struct{})
		stuck := func(ctx context.Context) (int, error) {
			<-ctx.Done()
			close(ended)
			<-drain // a build that is slow to return
			return 0, ctx.Err()
		}
		ctxA, leaveA := context.WithCancel(context.Background())
		ctxB, leaveB := context.WithCancel(context.Background())
		a, b := ask(ctxA, &g, stuck), ask(ctxB, &g, stuck)
		synctest.Wait()
		leaveA()
		<-a
		time.Sleep(2 * Linger)
		select {
		case <-ended:
			t.Fatal("the build ended while a caller still waited")
		default:
		}
		leaveB()
		<-b
		left := time.Now()
		<-ended
		if took := time.Since(left); took != Linger {
			t.Errorf("the build ended %v after its last caller, want %v", took, Linger)
		}

		next := ask(context.Background(), &g, func(context.Context) (int, error) { return 9, nil })
		if got := <-next; got != (answer{9, nil}) {
			t.Errorf("the caller after an ended build got %+v, want its own build's 9", got)
		}
		close(drain)
		synctest.Wait()
		if n := len(g.builds); n != 0 {
			t.Errorf("%d builds left in the group", n)
		}
	})
}

// TestBuildPanicReachesEveryCaller, with the builder's value and stack.
func TestBuildPanicReachesEveryCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g Group[int]
		release := make(chan struct{})
		build := func(context.Context) (int, error) { <-release; panic("boom") }
		raised := make(chan any, 2)
		for range 2 {
			go func() {
				defer func() { raised <- recover() }()
				_, _ = g.Do(context.Background(), "k", build)
			}()
		}
		synctest.Wait()
		close(release)
		for range 2 {
			p, _ := (<-raised).(*Panic)
			if p == nil || p.Value != "boom" || len(p.Stack) == 0 {
				t.Errorf("a caller saw %v, want the build's panic with its stack", p)
			}
		}
	})
}

// TestBuildRunsOnItsStartersValues: the overlay reads request values, so the
// build's context carries them.
func TestBuildRunsOnItsStartersValues(t *testing.T) {
	type key struct{}
	var g Group[int]
	ctx := context.WithValue(context.Background(), key{}, 3)
	v, err := g.Do(ctx, "k", func(ctx context.Context) (int, error) {
		n, _ := ctx.Value(key{}).(int)
		return n, nil
	})
	if v != 3 || err != nil {
		t.Errorf("Do = %d, %v; want the starter's value 3", v, err)
	}
}
