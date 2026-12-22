package events

import (
	"context"
	"maps"
	"slices"
	"sync"
)

// armGroup is the goroutines Scheduler.Run starts, by name, so that Wait can
// join them and name those it leaves behind (issue #369, point 12).
type armGroup struct {
	wg sync.WaitGroup

	mu      sync.Mutex
	running map[string]int // goroutines not returned yet, by name; the dream loop has several
}

// start runs run on a goroutine of the group under name.
func (g *armGroup) start(name string, run func()) {
	g.count(name, 1)
	g.wg.Go(func() {
		defer g.count(name, -1)
		run()
	})
}

func (g *armGroup) count(name string, by int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running == nil {
		g.running = make(map[string]int)
	}
	if g.running[name] += by; g.running[name] == 0 {
		delete(g.running, name)
	}
}

// wait blocks until every goroutine of the group has returned or ctx ends,
// and returns the names of those still running then, sorted; nil for none.
func (g *armGroup) wait(ctx context.Context) []string {
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		g.wg.Wait()
	}()
	select {
	case <-joined:
		return nil
	case <-ctx.Done():
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Sorted(maps.Keys(g.running))
}
