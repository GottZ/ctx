package llm

// The window check before the call (#721, WalkRules.OverWindow): a row the
// prompt is proven not to fit is passed over as if it had refused the
// prompt (K27) — no acquire, no attempt, the floor raised to its window —
// and the walk stops with ErrPromptOverWindow when no larger or unknown
// window is left.

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
)

// overWindowRules proves the prompt over the window of every row named
// "small…" (a row that declares a counter); the other rows are not checked.
func overWindowRules() WalkRules {
	r := ptRules
	r.OverWindow = func(b *backends.Backend) bool { return strings.HasPrefix(b.Name, "small") }
	return r
}

func TestWalkOverWindowPassesRowsOver(t *testing.T) {
	cases := []struct {
		name      string
		chain     []backends.Backend
		script    map[string]ptStep
		wantCalls []string
		served    string
		stopOver  bool
		acquires  int64
	}{
		{"the larger row serves", []backends.Backend{ptChainRow("small", 1000), ptChainRow("large", 100000)}, nil,
			[]string{"large"}, "large", false, 1},
		{"no larger row: stop before any acquire", []backends.Backend{ptChainRow("small", 1000), ptChainRow("narrow", 500)}, nil,
			nil, "", true, 0},
		{"an unknown window is tried", []backends.Backend{ptChainRow("small", 1000), ptChainRow("open", 0)}, nil,
			[]string{"open"}, "open", false, 1},
		{"the floor skips a smaller unchecked row behind it", []backends.Backend{ptChainRow("small", 1000), ptChainRow("tiny", 800), ptChainRow("open", 0)}, nil,
			[]string{"open"}, "open", false, 1},
		{"an unchecked row is tried as before", []backends.Backend{ptChainRow("fits", 5000), ptChainRow("small", 1000)}, nil,
			[]string{"fits"}, "fits", false, 1},
		{"the last word is the window after a failed attempt", []backends.Backend{ptChainRow("open", 0), ptChainRow("small", 1000)},
			map[string]ptStep{"open": {status: 503}}, []string{"open"}, "", true, 1},
		{"a refusal floor and the check together", []backends.Backend{ptChainRow("mid", 2000), ptChainRow("small", 1000), ptChainRow("large", 100000)},
			map[string]ptStep{"mid": {status: 400}}, []string{"mid", "large"}, "large", false, 2},
		{"a checked row above a refusal floor raises it", []backends.Backend{ptChainRow("mid", 2000), ptChainRow("small", 4000), ptChainRow("wide", 3000), ptChainRow("open", 0)},
			map[string]ptStep{"mid": {status: 400}}, []string{"mid", "open"}, "open", false, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			acq := newPTAcquirer(t)
			w, served, attempts, err := ptRun(t, acq, c.chain, overWindowRules(), c.script)
			if !reflect.DeepEqual(w.calls, c.wantCalls) || len(attempts) != len(c.wantCalls) {
				t.Errorf("calls = %v attempts = %d, want %v", w.calls, len(attempts), c.wantCalls)
			}
			if got := acq.first.Load() + acq.next.Load(); got != c.acquires {
				t.Errorf("acquires = %d, want %d (a passed-over row takes no lease)", got, c.acquires)
			}
			switch {
			case c.stopOver && (served != nil || !errors.Is(err, ErrPromptOverWindow)):
				t.Fatalf("served = %v err = %v, want a stop with ErrPromptOverWindow", served, err)
			case !c.stopOver && (served == nil || served.Name != c.served || err != nil):
				t.Fatalf("served = %v err = %v, want %s", served, err, c.served)
			}
		})
	}
}

// Without the check (OverWindow nil) the walk is unchanged: the small row is
// attempted and its own answer decides.
func TestWalkOverWindowNilChangesNothing(t *testing.T) {
	w, served, _, err := ptRun(t, newPTAcquirer(t), []backends.Backend{ptChainRow("small", 1000), ptChainRow("large", 100000)}, ptRules, nil)
	if err != nil || served == nil || served.Name != "small" || !reflect.DeepEqual(w.calls, []string{"small"}) {
		t.Fatalf("served = %v err = %v calls = %v, want small", served, err, w.calls)
	}
}

// Among equal rows the dispatcher picks the member (StepAcquirer): a member
// the prompt cannot fit is no candidate, even when it is the free one. Here
// the larger row is busy for a moment and its smaller equal peer is free;
// the walk waits for the larger row instead of taking the peer.
func TestWalkOverWindowEqualRowsChooseOnlyRowsThatFit(t *testing.T) {
	d := slotDispatcher(t, 1, "http://row-large:1", "http://row-small:1")
	adm := Admission{Admitter: d, Class: dispatch.ClassBackground}
	holder, _, err := d.Acquire(context.Background(), dispatch.Request{Target: dispatch.Target{Origin: "http://row-large:1"}, Class: dispatch.ClassBackground})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		holder.Release()
	}()
	large, small := prioRow("large", "http://row-large:1", 80), prioRow("small", "http://row-small:1", 80)
	large.NumCtx, small.NumCtx = 100000, 1000
	rules := overWindowRules()
	rules.AllowedClasses = []dispatch.Class{dispatch.ClassBackground}
	var wired []string
	attempt := func(_ context.Context, b *backends.Backend, _ *dispatch.Lease, _ time.Duration) (dispatch.Usage, bool, error) {
		wired = append(wired, b.Name)
		return dispatch.Usage{}, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	served, _, err := WalkChain(ctx, []backends.Backend{large, small}, "chat", stepAcquirer{adm}, nil, rules, attempt)
	if err != nil || served == nil || served.Name != "large" || !reflect.DeepEqual(wired, []string{"large"}) {
		t.Fatalf("served %v err %v wired %v, want the larger row once it is free", served, err, wired)
	}
}
