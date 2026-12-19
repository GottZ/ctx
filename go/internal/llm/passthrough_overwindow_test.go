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
	"github.com/GottZ/ctx/internal/httpx"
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
		{"the last word is the window after a failed row the floor rules out", []backends.Backend{ptChainRow("narrow", 500), ptChainRow("small", 1000)},
			map[string]ptStep{"narrow": {status: 503}}, []string{"narrow"}, "", true, 1},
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

// peerChainRow is a ctx peer of window numCtx: a row the busy rule keeps
// after a busy answer (failover.ReachPeer), and one that can answer busy.
func peerChainRow(name string, numCtx int) backends.Backend {
	b := ptChainRow(name, numCtx)
	b.ProviderClass, b.Locality = backends.ProviderCtx, backends.LocalityLAN
	return b
}

// The walk ends because no row left can take the prompt (the window floor
// of K27, raised by a refusal or by the check before the call). That is the
// prompt's fault only when no row of the chain could still serve it: each
// row that serves the role has a known window at or below the floor, or
// refused the prompt itself. A row of a larger or unknown window that
// failed for another reason — busy, a 5xx, a dead connection — or that the
// busy rule left out may take the prompt on a retry: the walk then ends as
// one that ran out of rows (the busy refusal after a busy answer, else the
// failure of that row), never with a refusal of the prompt (#726 review,
// #732).
func TestWalkWindowEndAnswersAnOpenRow(t *testing.T) {
	type want int
	const (
		wantOver  want = iota // ErrPromptOverWindow
		wantBusy              // the peer-busy refusal (an admission error)
		want503               // the 503 of the failed open row, wrapped
		want400               // the refusal of the row that set the floor
	)
	busy := ptStep{err: busyPeerAnswer(4 * time.Second)}
	k27 := ptRules // the window rule alone, no check before the call
	cases := []struct {
		name   string
		rules  WalkRules
		chain  []backends.Backend
		script map[string]ptStep
		calls  []string
		want   want
	}{
		// The check before the call ends the walk.
		{"a failed row of unknown window", overWindowRules(), []backends.Backend{ptChainRow("open", 0), ptChainRow("small", 1000)},
			map[string]ptStep{"open": {status: 503}}, []string{"open"}, want503},
		{"a failed row of a larger window", overWindowRules(), []backends.Backend{ptChainRow("wide", 5000), ptChainRow("small", 1000)},
			map[string]ptStep{"wide": {status: 503}}, []string{"wide"}, want503},
		{"a busy peer of unknown window", overWindowRules(), []backends.Backend{peerChainRow("peer", 0), peerChainRow("small", 1000)},
			map[string]ptStep{"peer": busy}, []string{"peer"}, wantBusy},
		{"a row the busy rule left out", overWindowRules(), []backends.Backend{peerChainRow("peer", 500), ptChainRow("far", 0), peerChainRow("small", 1000)},
			map[string]ptStep{"peer": busy}, []string{"peer"}, wantBusy},
		{"a busy peer the floor rules out", overWindowRules(), []backends.Backend{peerChainRow("peer", 500), peerChainRow("small", 1000)},
			map[string]ptStep{"peer": busy}, []string{"peer"}, wantOver},
		{"a row of unknown window that refused the prompt", overWindowRules(), []backends.Backend{ptChainRow("open", 0), ptChainRow("small", 1000)},
			map[string]ptStep{"open": {status: 400}}, []string{"open"}, wantOver},
		{"a row of unknown window that does not know the model", overWindowRules(), []backends.Backend{ptChainRow("open", 0), ptChainRow("small", 1000)},
			map[string]ptStep{"open": {status: 404}}, []string{"open"}, wantOver},
		// A far row behind a busy peer is not asked (the busy rule): the walk
		// answers for the busy answer that kept it out, also when the window
		// rules the busy peer out. Asked before the peer, its own failure is
		// the answer (#732: the order decides whether the row is asked).
		{"a far row left out behind a busy row the window rules out", overWindowRules(), []backends.Backend{peerChainRow("peer", 500), ptChainRow("far", 0), peerChainRow("small", 1000)},
			map[string]ptStep{"peer": busy, "far": {status: 503}}, []string{"peer"}, wantBusy},
		{"the same far row asked before the busy row", overWindowRules(), []backends.Backend{ptChainRow("far", 0), peerChainRow("peer", 500), peerChainRow("small", 1000)},
			map[string]ptStep{"peer": busy, "far": {status: 503}}, []string{"far", "peer"}, want503},
		// The same for a row whose credentials fail (#732 point 5): left out,
		// it counts as busy; asked, its own answer rules it out and the
		// check's proof answers. The busy rule's order decides between a
		// retry and a shorter prompt.
		{"a row whose credentials fail left out behind a busy row the window rules out", overWindowRules(), []backends.Backend{peerChainRow("peer", 500), ptChainRow("far", 0), peerChainRow("small", 1000)},
			map[string]ptStep{"peer": busy, "far": {status: 401}}, []string{"peer"}, wantBusy},
		{"the same row whose credentials fail asked before the busy row", overWindowRules(), []backends.Backend{ptChainRow("far", 0), peerChainRow("peer", 500), peerChainRow("small", 1000)},
			map[string]ptStep{"peer": busy, "far": {status: 401}}, []string{"far", "peer"}, wantOver},
		{"a row the busy rule left out and the check rules out", overWindowRules(), []backends.Backend{peerChainRow("peer", 500), ptChainRow("smallfar", 2000), peerChainRow("small", 1000)},
			map[string]ptStep{"peer": busy}, []string{"peer"}, wantOver},
		{"a row without a model for the role", overWindowRules(), []backends.Backend{ptChainRow("narrow", 500), {Name: "other", Host: "http://other.invalid:1", ModelMap: map[string]backends.ModelSpec{"embed": {Model: "e"}}}, ptChainRow("small", 1000)},
			map[string]ptStep{"narrow": {status: 503}}, []string{"narrow"}, wantOver},
		// A refusal ends the walk (K27).
		{"K27: a busy peer of unknown window before the refusal", k27, []backends.Backend{peerChainRow("peer", 0), peerChainRow("spark", 262144), ptChainRow("cpu", 98304)},
			map[string]ptStep{"peer": busy, "spark": {status: 400}}, []string{"peer", "spark"}, wantBusy},
		// The refusal is no answer while a larger row that may take the
		// prompt failed for another reason (#732 point 6).
		{"K27: a failed row of a larger window before the refusal", k27, []backends.Backend{ptChainRow("wide", 500000), ptChainRow("spark", 262144)},
			map[string]ptStep{"wide": {status: 503}, "spark": {status: 400}}, []string{"wide", "spark"}, want503},
		{"K27: a busy peer the floor rules out", k27, []backends.Backend{peerChainRow("peer", 100000), peerChainRow("spark", 262144)},
			map[string]ptStep{"peer": busy, "spark": peerRefusal(262144)}, []string{"peer", "spark"}, want400},
		// A ctx row's refusal counts at the window it names (#732 point 5),
		// not at the one declared for it: a busy peer at or below that
		// window is passed over, one above it is asked and stays open; a
		// refusal that names no window rules nothing out but its own row.
		{"K27: a busy peer at or below the window a peer's refusal names", k27, []backends.Backend{peerChainRow("spark", 262144), peerChainRow("peer", 100000)},
			map[string]ptStep{"peer": busy, "spark": peerRefusal(100000)}, []string{"spark"}, want400},
		{"K27: a busy peer above the window a peer's refusal names", k27, []backends.Backend{peerChainRow("spark", 262144), peerChainRow("peer", 100000)},
			map[string]ptStep{"peer": busy, "spark": peerRefusal(50000)}, []string{"spark", "peer"}, wantBusy},
		{"K27: a busy peer behind a peer's refusal that names no window", k27, []backends.Backend{peerChainRow("peer", 100000), peerChainRow("spark", 262144)},
			map[string]ptStep{"peer": busy, "spark": peerRefusal(0)}, []string{"peer", "spark"}, wantBusy},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, served, _, err := ptRun(t, newPTAcquirer(t), c.chain, c.rules, c.script)
			if served != nil || !reflect.DeepEqual(w.calls, c.calls) {
				t.Fatalf("served %v calls %v, want no row served after %v", served, w.calls, c.calls)
			}
			var se *httpx.StatusError
			over, peerBusy := errors.Is(err, ErrPromptOverWindow), IsAdmissionError(err) && errors.Is(err, dispatch.ErrPeerBusy)
			switch c.want {
			case wantOver:
				if !over {
					t.Fatalf("err = %v, want ErrPromptOverWindow: no row of the chain can take the prompt", err)
				}
			case wantBusy:
				var rej *dispatch.RejectionError
				if !peerBusy || over || !errors.As(err, &rej) {
					t.Fatalf("err = %v, want the peer-busy refusal: the busy row may take the prompt once it has room", err)
				}
				if rej.RetryAfter != 4*time.Second {
					t.Fatalf("Retry-After %s, want the busy answer's 4s", rej.RetryAfter)
				}
			case want503:
				if over || !errors.As(err, &se) || se.Code != 503 {
					t.Fatalf("err = %v, want the 503 of the failed row: it may take the prompt on a retry", err)
				}
			case want400:
				if over || peerBusy || !errors.As(err, &se) || se.Code != 400 {
					t.Fatalf("err = %v, want the 400 of the refusal", err)
				}
			}
		})
	}
}
