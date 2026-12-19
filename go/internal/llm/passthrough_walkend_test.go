package llm

// The answer at the end of a gateway walk does not depend on the order of the
// rows (#732, points 4, 6 and 9 of the follow-up to #726). A walk that runs
// out of rows ends one of three ways, decided over every row of the chain:
//
//   - every row is ruled out for the prompt (a known window at or below the
//     floor, proven over its window by the check, or its own answer: it
//     refused the prompt or does not know the model) ⇒ the window answer:
//     ErrPromptOverWindow when the check proves the prompt over a row at the
//     floor's window, else the engine's refusal at that window, else the
//     last refusal by a row of unknown window;
//   - a row that could still take the prompt answered busy (or the busy rule
//     left it out) ⇒ the peer-busy refusal, its Retry-After from those
//     answers only;
//   - else a row that could still take the prompt failed otherwise ⇒
//     ExhaustedError naming that failure, its Retry-After from the failures
//     of such rows only.
//
// Each case runs in every order of its rows and must give the same answer.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/httpx"
)

// endWant is the answer a walk-end case expects. Exactly one of the fields
// is set.
type endWant struct {
	over    bool          // ErrPromptOverWindow
	refusal string        // the refusal of this row, as the row answered it
	busy    time.Duration // the peer-busy refusal with this Retry-After
	open    []string      // ExhaustedError: these rows' failures are OpenFailures, Err is one of them
	plain   int           // a walk over rows that do not know the model: its last status, wrapped
}

func (w endWant) String() string {
	switch {
	case w.over:
		return "ErrPromptOverWindow"
	case w.refusal != "":
		return "the refusal of " + w.refusal
	case w.busy > 0:
		return fmt.Sprintf("the peer-busy refusal, Retry-After %s", w.busy)
	case len(w.open) > 0:
		return fmt.Sprintf("ExhaustedError over %v", w.open)
	}
	return fmt.Sprintf("a plain exhausted error over a %d", w.plain)
}

// permutations lists every order of n rows (n! of them).
func permutations(n int) [][]int {
	if n == 0 {
		return [][]int{{}}
	}
	var out [][]int
	for _, p := range permutations(n - 1) {
		for i := 0; i <= len(p); i++ {
			q := slices.Insert(slices.Clone(p), i, n-1)
			out = append(out, q)
		}
	}
	return out
}

func TestWalkEndAnswerIsTheSameInEveryOrder(t *testing.T) {
	status := func(code int, ra time.Duration, body string) ptStep {
		return ptStep{err: fmt.Errorf("llm: %w", &httpx.StatusError{Code: code, Body: body, RetryAfter: ra})}
	}
	refuse := func(name string) ptStep { return status(400, 0, "refused by "+name) }
	busy := func(ra time.Duration) ptStep { return ptStep{err: busyPeerAnswer(ra)} }
	transport := ptStep{err: fmt.Errorf("llm: request failed: %w", syscall.ECONNREFUSED)}
	check, k27 := overWindowRules(), ptRules // the check proves the prompt over every row named small…

	cases := []struct {
		name   string
		rules  WalkRules
		rows   []backends.Backend
		script map[string]ptStep
		want   endWant
	}{
		// #732 point 4: the busy answer of a row the window rules out is no
		// answer for the request; the open row's failure is.
		{"a busy row the window rules out and a failed open row", check,
			[]backends.Backend{peerChainRow("peer", 500), peerChainRow("open", 0), peerChainRow("small", 1000)},
			map[string]ptStep{"peer": busy(4 * time.Second), "open": transport}, endWant{open: []string{"open"}}},
		// #732 point 9: every row is ruled out, the last one by its own
		// refusal; a walk that runs out of rows naturally ends the same way.
		{"every row ruled out, one by its own refusal", check,
			[]backends.Backend{peerChainRow("peer", 500), peerChainRow("small", 1000), peerChainRow("open", 0)},
			map[string]ptStep{"peer": busy(4 * time.Second), "open": refuse("open")}, endWant{over: true}},
		// #732 point 6: a row of unknown window failed, a row of known window
		// refused the prompt: the prompt may fit the first on a retry.
		{"a failed row of unknown window and an engine's refusal", k27,
			[]backends.Backend{peerChainRow("open", 0), peerChainRow("spark", 1000)},
			map[string]ptStep{"open": status(503, 0, "open"), "spark": refuse("spark")}, endWant{open: []string{"open"}}},
		{"a failed row of unknown window and the check", check,
			[]backends.Backend{peerChainRow("open", 0), peerChainRow("small", 1000)},
			map[string]ptStep{"open": status(503, 0, "open")}, endWant{open: []string{"open"}}},
		// The busy answer comes from the rows that could still take the
		// prompt: their Retry-After, not the shorter one of a ruled-out row.
		{"a busy row the window rules out and an open busy row", check,
			[]backends.Backend{peerChainRow("narrow", 500), peerChainRow("open", 0), peerChainRow("small", 1000)},
			map[string]ptStep{"narrow": busy(2 * time.Second), "open": busy(7 * time.Second)}, endWant{busy: 7 * time.Second}},
		{"an open busy row, whatever else failed or refused", k27,
			[]backends.Backend{peerChainRow("open", 0), peerChainRow("spark", 1000), peerChainRow("other", 0)},
			map[string]ptStep{"open": busy(4 * time.Second), "spark": refuse("spark"), "other": status(503, 0, "other")}, endWant{busy: 4 * time.Second}},
		// The window answer: refusals alone, the one at the floor's window.
		{"engine refusals only: the largest known window answers", k27,
			[]backends.Backend{peerChainRow("narrow", 500), peerChainRow("mid", 1000), peerChainRow("wide", 2000)},
			map[string]ptStep{"narrow": busy(3 * time.Second), "mid": refuse("mid"), "wide": refuse("wide")}, endWant{refusal: "wide"}},
		{"the check and an engine's refusal at the same window", check,
			[]backends.Backend{peerChainRow("small", 1000), peerChainRow("spark", 1000)},
			map[string]ptStep{"spark": refuse("spark")}, endWant{over: true}},
		{"a refusal and a row that does not know the model", k27,
			[]backends.Backend{peerChainRow("open", 0), peerChainRow("lost", 0)},
			map[string]ptStep{"open": refuse("open"), "lost": status(404, 0, "lost")}, endWant{refusal: "open"}},
		{"rows that do not know the model only", k27,
			[]backends.Backend{peerChainRow("a", 0), peerChainRow("b", 0)},
			map[string]ptStep{"a": status(404, 0, "a"), "b": status(404, 0, "b")}, endWant{plain: 404}},
		{"failed open rows only", k27,
			[]backends.Backend{peerChainRow("a", 0), peerChainRow("b", 0)},
			map[string]ptStep{"a": status(503, 3*time.Second, "a"), "b": status(502, 0, "b")}, endWant{open: []string{"a", "b"}}},
		// A declaring row the busy rule leaves out (a far row after a busy
		// peer) still proves the prompt over its window: the busy peer below
		// it is ruled out, in either order.
		{"a declaring row the busy rule left out", check,
			[]backends.Backend{peerChainRow("peer", 500), ptChainRow("small", 1000)},
			map[string]ptStep{"peer": busy(4 * time.Second)}, endWant{over: true}},
		// A row without a model for the role is no row of the request, left
		// out by the busy rule or not, and its window proves nothing.
		{"a row without a model for the role the busy rule left out", check,
			[]backends.Backend{peerChainRow("peer", 500), {Name: "other", Host: "http://other.invalid:1", ModelMap: map[string]backends.ModelSpec{"embed": {Model: "e"}}}, peerChainRow("small", 1000)},
			map[string]ptStep{"peer": busy(4 * time.Second)}, endWant{over: true}},
		// A row that loops stays open (#732 point 5 is not this PR): with
		// the refusing row ruled out, its loop is the answer.
		{"a looping row and an engine's refusal", k27,
			[]backends.Backend{peerChainRow("loop", 0), peerChainRow("spark", 1000)},
			map[string]ptStep{"loop": status(508, 0, `{"error":{"code":"federation_loop"}}`), "spark": refuse("spark")}, endWant{open: []string{"loop"}}},
		{"a declaring row without a model for the role", check,
			[]backends.Backend{peerChainRow("wide", 1500), {Name: "smallembed", Host: "http://smallembed.invalid:1", NumCtx: 2000, ModelMap: map[string]backends.ModelSpec{"embed": {Model: "e"}}}, peerChainRow("small", 1000)},
			map[string]ptStep{"wide": status(503, 0, "wide")}, endWant{open: []string{"wide"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, order := range permutations(len(c.rows)) {
				chain := make([]backends.Backend, len(order))
				names := make([]string, len(order))
				for i, j := range order {
					chain[i] = c.rows[j]
					names[i] = c.rows[j].Name
				}
				w, served, _, err := ptRun(t, newPTAcquirer(t), chain, c.rules, c.script)
				if served != nil {
					t.Fatalf("order %v: served by %s, want no row served", names, served.Name)
				}
				if msg := walkEndMismatch(err, c.want, c.script); msg != "" {
					t.Errorf("order %v (calls %v): %s; want %s, got %v", names, w.calls, msg, c.want, err)
				}
			}
		})
	}
}

// walkEndMismatch says how err differs from want ("" when it does not).
func walkEndMismatch(err error, want endWant, script map[string]ptStep) string {
	over := errors.Is(err, ErrPromptOverWindow)
	peerBusy := IsAdmissionError(err) && errors.Is(err, dispatch.ErrPeerBusy)
	var ee *ExhaustedError
	exhausted := errors.As(err, &ee)
	switch {
	case want.over:
		if !over {
			return "not ErrPromptOverWindow"
		}
	case want.refusal != "":
		if over || peerBusy || exhausted || !errors.Is(err, script[want.refusal].err) {
			return "not the refusal of " + want.refusal
		}
	case want.busy > 0:
		var rej *dispatch.RejectionError
		if !peerBusy || !errors.As(err, &rej) {
			return "not the peer-busy refusal"
		}
		if rej.RetryAfter != want.busy {
			return fmt.Sprintf("Retry-After %s", rej.RetryAfter)
		}
	case len(want.open) > 0:
		if !exhausted || over || peerBusy {
			return "not an ExhaustedError"
		}
		// The rows' errors are distinct values: errors.Is is identity here.
		openRow := func(e error) bool {
			return slices.ContainsFunc(want.open, func(name string) bool { return errors.Is(e, script[name].err) })
		}
		if !openRow(ee.Err) {
			return "Err is no failure of an open row"
		}
		if len(ee.OpenFailures) != len(want.open) || !errors.Is(ee.Err, ee.OpenFailures[len(ee.OpenFailures)-1]) {
			return fmt.Sprintf("OpenFailures %v", ee.OpenFailures)
		}
		for _, e := range ee.OpenFailures {
			if !openRow(e) {
				return fmt.Sprintf("OpenFailures %v holds a failure of a ruled-out row", ee.OpenFailures)
			}
		}
	default:
		var se *httpx.StatusError
		if over || peerBusy || exhausted || !errors.As(err, &se) || se.Code != want.plain ||
			!strings.Contains(err.Error(), "chain exhausted") {
			return "not a plain exhausted error"
		}
	}
	return ""
}
