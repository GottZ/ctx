package llm

// The answer at the end of a gateway walk does not depend on the order of the
// rows (#732, points 4, 6 and 9 of the follow-up to #726). A walk that runs
// out of rows ends one of three ways, decided over every row of the chain:
//
//   - every row is ruled out for the prompt (a known window at or below the
//     floor, proven over its window by the check, or its own answer: it
//     refused the prompt, does not know the model, or failed for a reason
//     only an operator heals — auth, billing, no_providers —; a row that
//     loops only next to a window answer) ⇒ the window answer:
//     ErrPromptOverWindow when the check proves the prompt over a row at the
//     floor's window, else the engine's refusal at that window, else the
//     last refusal by a row of unknown window;
//   - a row that could still take the prompt answered busy (or the busy rule
//     left it out) ⇒ the peer-busy refusal, its Retry-After from those
//     answers only;
//   - else a row that could still take the prompt failed otherwise ⇒
//     ExhaustedError naming that failure, its Retry-After from the failures
//     of such rows only;
//   - without a window answer a looping row stays open (its 508), and with
//     no row open the failures only an operator heals are the answer, as
//     before #732 point 5.
//
// Each case runs in every order of its rows and must give the same answer.

import (
	"context"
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

// endWant is the answer a walk-end case expects. Exactly one of over,
// refusal, busy, open and plain is set; window goes with over and refusal.
type endWant struct {
	over    bool          // ErrPromptOverWindow
	refusal string        // the refusal of this row, as the row answered it
	busy    time.Duration // the peer-busy refusal with this Retry-After
	open    []string      // ExhaustedError: these rows' failures are OpenFailures, Err is one of them
	plain   int           // a walk over rows that do not know the model: its last status, wrapped
	// window is the window the window answer names (OverWindow; 0: none,
	// the refusal of a row of unknown window or of a ctx row that named
	// none).
	window int
}

func (w endWant) String() string {
	switch {
	case w.over:
		return fmt.Sprintf("ErrPromptOverWindow at window %d", w.window)
	case w.refusal != "":
		return fmt.Sprintf("the refusal of %s at window %d", w.refusal, w.window)
	case w.busy > 0:
		return fmt.Sprintf("the peer-busy refusal, Retry-After %s", w.busy)
	case len(w.open) > 0:
		return fmt.Sprintf("ExhaustedError over %v", w.open)
	}
	return fmt.Sprintf("a plain exhausted error over a %d", w.plain)
}

// noProvidersBody is OpenRouter's answer when no provider may serve the
// model (Classify: no_providers on a row of provider class openrouter).
const noProvidersBody = `{"error":{"message":"No allowed providers are available for the selected model.","code":404}}`

// peerRefusal is a ctx gateway's window answer (#732 point 5): 400
// context_length_exceeded naming window in error.over_window, the window
// its walk decided at; window 0 names none (an instance before #732 point
// 5, or a walk that decided at no known window). Each call is a distinct
// error value.
func peerRefusal(window int) ptStep {
	over := ""
	if window > 0 {
		over = fmt.Sprintf(`,"over_window":%d`, window)
	}
	return ptStep{err: fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400,
		Body: `{"error":{"message":"This model's maximum context length is 1 tokens; reduce the length of the messages.","type":"invalid_request_error","param":null,"code":"context_length_exceeded"` + over + `}}`})}
}

// routerChainRow is a chat row of provider class openrouter.
func routerChainRow(name string, numCtx int) backends.Backend {
	b := ptChainRow(name, numCtx)
	b.ProviderClass = backends.ProviderOpenRouter
	return b
}

// classedError is an attempt error that names its own failover class, as
// embed's register check does for a vector of another model's length
// (ClassModelMismatch).
type classedError struct{ class backends.ErrClass }

func (e *classedError) Error() string { return "classed " + e.class.String() }

func (e *classedError) FailoverClass() backends.ErrClass { return e.class }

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
	loop := func() ptStep { return status(508, 0, `{"error":{"code":"federation_loop"}}`) }
	check, k27 := overWindowRules(), ptRules // the check proves the prompt over every row named small…
	noWindow := ptRules
	noWindow.WindowRule = false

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
			map[string]ptStep{"peer": busy(4 * time.Second), "open": refuse("open")}, endWant{over: true, window: 1000}},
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
			map[string]ptStep{"narrow": busy(3 * time.Second), "mid": peerRefusal(1000), "wide": peerRefusal(2000)}, endWant{refusal: "wide", window: 2000}},
		{"engine refusals only, rows of this instance", k27,
			[]backends.Backend{ptChainRow("narrow", 500), ptChainRow("mid", 1000), ptChainRow("wide", 2000)},
			map[string]ptStep{"narrow": refuse("narrow"), "mid": refuse("mid"), "wide": refuse("wide")}, endWant{refusal: "wide", window: 2000}},
		// A ctx row's refusal is the end of the peer's own walk, decided over
		// the peer's rows: a peer whose larger rows failed for a reason a
		// retry cannot heal, or whose way to them loops back here, refuses
		// far below the window declared for its row. It counts at the window
		// its answer names (error.over_window, the peer's floor: #732 point
		// 5), like an engine's refusal at its own window, the declared window
		// never; without one it counts like the refusal of a row of unknown
		// window.
		{"a peer's refusal that names a window below an engine's refusal", k27,
			[]backends.Backend{peerChainRow("peer", 200000), ptChainRow("own", 2000)},
			map[string]ptStep{"peer": peerRefusal(1000), "own": refuse("own")}, endWant{refusal: "own", window: 2000}},
		{"a peer's refusal that names a window above an engine's refusal", k27,
			[]backends.Backend{peerChainRow("peer", 200000), ptChainRow("own", 2000)},
			map[string]ptStep{"peer": peerRefusal(5000), "own": refuse("own")}, endWant{refusal: "peer", window: 5000}},
		{"a peer's refusal that names no window and an engine's refusal", k27,
			[]backends.Backend{peerChainRow("peer", 200000), ptChainRow("own", 2000)},
			map[string]ptStep{"peer": peerRefusal(0), "own": refuse("own")}, endWant{refusal: "own", window: 2000}},
		{"a peer's refusal that names no window alone", k27,
			[]backends.Backend{peerChainRow("peer", 200000), peerChainRow("lost", 0)},
			map[string]ptStep{"peer": peerRefusal(0), "lost": status(404, 0, "lost")}, endWant{refusal: "peer"}},
		// A row of a smaller window that fails after a peer's refusal: open
		// when its window lies above the one the peer named (it may hold the
		// prompt on a retry), ruled out at or below it.
		{"a peer's refusal below a row that fails", k27,
			[]backends.Backend{peerChainRow("peer", 200000), ptChainRow("own", 2000)},
			map[string]ptStep{"peer": peerRefusal(1000), "own": status(503, 0, "own")}, endWant{open: []string{"own"}}},
		{"a peer's refusal at the window of a row that fails", k27,
			[]backends.Backend{peerChainRow("peer", 200000), ptChainRow("own", 2000)},
			map[string]ptStep{"peer": peerRefusal(2000), "own": status(503, 0, "own")}, endWant{refusal: "peer", window: 2000}},
		{"a peer's refusal that names no window and a row that fails", k27,
			[]backends.Backend{peerChainRow("peer", 200000), ptChainRow("own", 2000)},
			map[string]ptStep{"peer": peerRefusal(0), "own": status(503, 0, "own")}, endWant{open: []string{"own"}}},
		{"a peer's refusal above a busy peer", k27,
			[]backends.Backend{peerChainRow("refuser", 200000), peerChainRow("busy", 100000)},
			map[string]ptStep{"refuser": peerRefusal(200000), "busy": busy(2 * time.Second)}, endWant{refusal: "refuser", window: 200000}},
		{"a peer's refusal below a busy peer", k27,
			[]backends.Backend{peerChainRow("refuser", 200000), peerChainRow("busy", 100000)},
			map[string]ptStep{"refuser": peerRefusal(50000), "busy": busy(2 * time.Second)}, endWant{busy: 2 * time.Second}},
		// Without the window rule no refusal counts at a window, a peer's
		// neither: the busy peer stays open.
		{"a peer's refusal without the window rule", noWindow,
			[]backends.Backend{peerChainRow("refuser", 200000), peerChainRow("busy", 100000)},
			map[string]ptStep{"refuser": peerRefusal(200000), "busy": busy(2 * time.Second)}, endWant{busy: 2 * time.Second}},
		{"two peers that refuse: the larger window answers", k27,
			[]backends.Backend{peerChainRow("a", 2000), peerChainRow("b", 1000)},
			map[string]ptStep{"a": peerRefusal(2000), "b": peerRefusal(1000)}, endWant{refusal: "a", window: 2000}},
		{"the check and an engine's refusal at the same window", check,
			[]backends.Backend{peerChainRow("small", 1000), peerChainRow("spark", 1000)},
			map[string]ptStep{"spark": peerRefusal(1000)}, endWant{over: true, window: 1000}},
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
			map[string]ptStep{"peer": busy(4 * time.Second)}, endWant{over: true, window: 1000}},
		// A row without a model for the role is no row of the request, left
		// out by the busy rule or not, and its window proves nothing.
		{"a row without a model for the role the busy rule left out", check,
			[]backends.Backend{peerChainRow("peer", 500), {Name: "other", Host: "http://other.invalid:1", ModelMap: map[string]backends.ModelSpec{"embed": {Model: "e"}}}, peerChainRow("small", 1000)},
			map[string]ptStep{"peer": busy(4 * time.Second)}, endWant{over: true, window: 1000}},
		// A row that loops is ruled out where a window answer exists (#732
		// point 5, C'): the prompt is over every row that could serve it, and
		// that is what the client can act on. Changed from #735, which
		// answered the loop here.
		{"a looping row and an engine's refusal", k27,
			[]backends.Backend{peerChainRow("loop", 0), peerChainRow("spark", 1000)},
			map[string]ptStep{"loop": loop(), "spark": peerRefusal(1000)}, endWant{refusal: "spark", window: 1000}},
		{"a declaring row without a model for the role", check,
			[]backends.Backend{peerChainRow("wide", 1500), {Name: "smallembed", Host: "http://smallembed.invalid:1", NumCtx: 2000, ModelMap: map[string]backends.ModelSpec{"embed": {Model: "e"}}}, peerChainRow("small", 1000)},
			map[string]ptStep{"wide": status(503, 0, "wide")}, endWant{open: []string{"wide"}}},

		// #732 point 5, B: a row that failed for a reason only an operator
		// heals (ctx's credentials for it: auth; its account: billing; the
		// provider's routing for the model: no_providers) is ruled out like a
		// row that does not know the model; a retry meets the same answer.
		// With every other row ruled out for the prompt, the window answer
		// is the answer.
		{"a row whose credentials fail and an engine's refusal", k27,
			[]backends.Backend{ptChainRow("auth", 0), ptChainRow("spark", 1000)},
			map[string]ptStep{"auth": status(401, 7*time.Second, "auth"), "spark": refuse("spark")}, endWant{refusal: "spark", window: 1000}},
		{"a row whose account is spent and the check", check,
			[]backends.Backend{ptChainRow("billing", 0), peerChainRow("small", 1000)},
			map[string]ptStep{"billing": status(402, 0, "billing")}, endWant{over: true, window: 1000}},
		{"a row without providers for the model and an engine's refusal", k27,
			[]backends.Backend{routerChainRow("router", 0), ptChainRow("spark", 1000)},
			map[string]ptStep{"router": status(404, 0, noProvidersBody), "spark": refuse("spark")}, endWant{refusal: "spark", window: 1000}},
		// Its own answer rules the row out whatever its window, a larger one
		// too.
		{"a row of a larger window whose credentials fail and an engine's refusal", k27,
			[]backends.Backend{ptChainRow("auth", 5000), ptChainRow("spark", 1000)},
			map[string]ptStep{"auth": status(403, 0, "auth"), "spark": refuse("spark")}, endWant{refusal: "spark", window: 1000}},
		{"a looping row, a row whose credentials fail and an engine's refusal", k27,
			[]backends.Backend{peerChainRow("loop", 0), ptChainRow("auth", 0), ptChainRow("spark", 1000)},
			map[string]ptStep{"loop": loop(), "auth": status(401, 0, "auth"), "spark": refuse("spark")}, endWant{refusal: "spark", window: 1000}},
		// Without a window answer such rows stay the answer, as before.
		{"rows only an operator heals", k27,
			[]backends.Backend{ptChainRow("auth", 0), ptChainRow("billing", 0), routerChainRow("router", 0)},
			map[string]ptStep{"auth": status(401, 0, "auth"), "billing": status(402, 0, "billing"), "router": status(404, 0, noProvidersBody)},
			endWant{open: []string{"auth", "billing", "router"}}},
		{"a row whose credentials fail and a row that does not know the model", k27,
			[]backends.Backend{ptChainRow("auth", 0), peerChainRow("lost", 0)},
			map[string]ptStep{"auth": status(401, 0, "auth"), "lost": status(404, 0, "lost")}, endWant{open: []string{"auth"}}},
		// A row a retry may heal is open beside them: its failure answers,
		// read against such rows only (no Retry-After of the broken row).
		{"a row whose credentials fail and a failed open row", k27,
			[]backends.Backend{ptChainRow("auth", 0), peerChainRow("open", 0), ptChainRow("spark", 1000)},
			map[string]ptStep{"auth": status(401, time.Second, "auth"), "open": status(503, 9*time.Second, "open"), "spark": refuse("spark")},
			endWant{open: []string{"open"}}},
		{"a row whose account is spent and a failed open row, no window answer", k27,
			[]backends.Backend{ptChainRow("billing", 0), peerChainRow("open", 0)},
			map[string]ptStep{"billing": status(402, time.Second, "billing"), "open": transport}, endWant{open: []string{"open"}}},
		{"an open busy row and a row whose account is spent", k27,
			[]backends.Backend{peerChainRow("peer", 0), ptChainRow("billing", 0), ptChainRow("spark", 1000)},
			map[string]ptStep{"peer": busy(4 * time.Second), "billing": status(402, 0, "billing"), "spark": refuse("spark")}, endWant{busy: 4 * time.Second}},
		// The classes a retry may heal stay open beside a refusal: a rate
		// limit, a dead connection, an endpoint that answered with another
		// model under the name (a server that answers every name with the
		// model it has loaded may have the right one loaded again).
		{"a rate-limited row and an engine's refusal", k27,
			[]backends.Backend{ptChainRow("limited", 0), ptChainRow("spark", 1000)},
			map[string]ptStep{"limited": status(429, 3*time.Second, "limited"), "spark": refuse("spark")}, endWant{open: []string{"limited"}}},
		{"a dead connection and an engine's refusal", k27,
			[]backends.Backend{ptChainRow("dead", 0), ptChainRow("spark", 1000)},
			map[string]ptStep{"dead": transport, "spark": refuse("spark")}, endWant{open: []string{"dead"}}},
		{"a row of another model under the name and an engine's refusal", k27,
			[]backends.Backend{ptChainRow("swapped", 0), ptChainRow("spark", 1000)},
			map[string]ptStep{"swapped": {err: &classedError{class: backends.ClassModelMismatch}}, "spark": refuse("spark")},
			endWant{open: []string{"swapped"}}},

		// #732 point 5, C': a looping row is ruled out only where a window
		// answer exists. Without one its 508 stays the answer, so the
		// instance before this one passes the row by instead of cooling it
		// for every caller (F-W10).
		{"a looping row and the check", check,
			[]backends.Backend{peerChainRow("loop", 0), peerChainRow("small", 1000)},
			map[string]ptStep{"loop": loop()}, endWant{over: true, window: 1000}},
		{"a looping row, a failed open row and an engine's refusal", k27,
			[]backends.Backend{peerChainRow("loop", 0), peerChainRow("open", 0), ptChainRow("spark", 1000)},
			map[string]ptStep{"loop": loop(), "open": status(503, 0, "open"), "spark": refuse("spark")}, endWant{open: []string{"open"}}},
		{"a looping row and a row that does not know the model", k27,
			[]backends.Backend{peerChainRow("loop", 0), peerChainRow("lost", 0)},
			map[string]ptStep{"loop": loop(), "lost": status(404, 0, "lost")}, endWant{open: []string{"loop"}}},
		{"a looping row and a row whose credentials fail", k27,
			[]backends.Backend{peerChainRow("loop", 0), ptChainRow("auth", 0)},
			map[string]ptStep{"loop": loop(), "auth": status(401, 0, "auth")}, endWant{open: []string{"loop"}}},
		{"looping rows only", k27,
			[]backends.Backend{peerChainRow("loopa", 0), peerChainRow("loopb", 0)},
			map[string]ptStep{"loopa": loop(), "loopb": loop()}, endWant{open: []string{"loopa", "loopb"}}},
		{"a looping row and a failed open row", k27,
			[]backends.Backend{peerChainRow("loop", 0), peerChainRow("open", 0)},
			map[string]ptStep{"loop": loop(), "open": status(503, 0, "open")}, endWant{open: []string{"loop", "open"}}},
		// A window answer without a floor: the refusal of a row of unknown
		// window rules out a looping row and a row fault as well.
		{"a looping row and a refusal by a row of unknown window", k27,
			[]backends.Backend{peerChainRow("loop", 0), ptChainRow("open", 0)},
			map[string]ptStep{"loop": loop(), "open": refuse("open")}, endWant{refusal: "open"}},
		{"a row whose credentials fail and a refusal by a row of unknown window", k27,
			[]backends.Backend{ptChainRow("auth", 0), ptChainRow("open", 0)},
			map[string]ptStep{"auth": status(401, 0, "auth"), "open": refuse("open")}, endWant{refusal: "open"}},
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
		if got := OverWindow(err); got != want.window {
			return fmt.Sprintf("names window %d", got)
		}
	case want.refusal != "":
		if over || peerBusy || exhausted || !errors.Is(err, script[want.refusal].err) {
			return "not the refusal of " + want.refusal
		}
		if got := OverWindow(err); got != want.window {
			return fmt.Sprintf("names window %d", got)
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

// The classes that stop the walk at their row never reach the end decision
// (#732 point 5 lists them as terminal): a 500 (the server ran the request),
// the attempt's deadline, a peer's spent quota, a cancel of the attempt's
// own. The answer is that row's error, also when a row after it would refuse
// the prompt.
func TestWalkStopClassesEndTheWalkAtTheirRow(t *testing.T) {
	for _, c := range []struct {
		name  string
		row   backends.Backend
		err   error
		class backends.ErrClass
	}{
		{"server_fault", ptChainRow("stop", 0), fmt.Errorf("llm: %w", &httpx.StatusError{Code: 500, Body: "x"}), backends.ClassServerFault},
		{"timeout", ptChainRow("stop", 0), fmt.Errorf("llm: %w", context.DeadlineExceeded), backends.ClassTimeout},
		{"quota_exhausted", peerChainRow("stop", 0), fmt.Errorf("llm: %w", &httpx.StatusError{Code: 429, Body: `{"error":{"code":"insufficient_quota"}}`}), backends.ClassQuotaExhausted},
		{"canceled", ptChainRow("stop", 0), fmt.Errorf("llm: %w", context.Canceled), backends.ClassCanceled},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := backends.Classify(c.err, c.row.ProviderClass); got != c.class {
				t.Fatalf("class %s, want %s", got, c.class)
			}
			w, served, _, err := ptRun(t, newPTAcquirer(t), []backends.Backend{c.row, ptChainRow("spark", 1000)}, ptRules,
				map[string]ptStep{"stop": {err: c.err}, "spark": {status: 400}})
			var ee *ExhaustedError
			if served != nil || !slices.Equal(w.calls, []string{"stop"}) || !errors.Is(err, c.err) || errors.As(err, &ee) {
				t.Fatalf("served %v calls %v err %v, want the walk stopped at its first row with that row's error", served, w.calls, err)
			}
		})
	}
}

// TestWalkEndARowWithoutItsKey: issue #785. A row refused because its
// api_key_ref did not resolve at the last reload is open, whatever the order:
// its refusal starts a reload, and a retry may be served. A row whose lookup
// answered that there is no key (KeyAbsent) is ruled out like one whose key
// the backend refuses.
func TestWalkEndARowWithoutItsKey(t *testing.T) {
	step := func(code int, body string) ptStep {
		return ptStep{err: fmt.Errorf("llm: %w", &httpx.StatusError{Code: code, Body: body})}
	}
	script := map[string]ptStep{"keyless": step(401, "no key"), "spark": step(400, "refused by spark")}
	for _, absent := range []bool{false, true} {
		keyless := ptChainRow("keyless", 0)
		keyless.APIKeyRef, keyless.KeyAbsent = "cloud-key", absent
		for _, chain := range [][]backends.Backend{{keyless, ptChainRow("spark", 1000)}, {ptChainRow("spark", 1000), keyless}} {
			_, _, attempts, err := ptRun(t, newPTAcquirer(t), chain, ptRules, script)
			var ee *ExhaustedError
			switch {
			case absent && (OverWindow(err) != 1000 || errors.As(err, &ee)):
				t.Errorf("there is no key, chain %s first: %v, want spark's refusal at window 1000", chain[0].Name, err)
			case !absent && (!errors.As(err, &ee) || len(ee.OpenFailures) != 1 || OverWindow(err) != 0):
				t.Errorf("the lookup got no answer, chain %s first: %v, want the row's failure as an open one", chain[0].Name, err)
			}
			if !slices.ContainsFunc(attempts, func(a ChainAttempt) bool { return a.Backend == "keyless" && a.Class == "key_unresolved" }) {
				t.Errorf("attempts %+v, want keyless as key_unresolved", attempts)
			}
		}
	}
}
