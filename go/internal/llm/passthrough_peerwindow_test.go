package llm

// A ctx row's refusal of the prompt counts at the window its answer names
// (#732 point 5, review P746): the peer's window answer carries the window
// its own walk decided at (error.over_window: the prompt fits no window up
// to and including it, shown by an engine's refusal or the check there).
// The walk raises its floor to that window while it goes on, as after an
// engine's refusal at its own window, and never to the window declared for
// the ctx row: a peer refuses far below that one when its larger rows fail
// with their credentials, their account or a loop back here. A ctx row whose
// answer names no window (an instance before this change) refuses like a row
// of unknown window. The cases run on the walk with a full row (a held lease
// on a target of one slot), not on the pass-through dispatcher alone (F4).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/httpx"
)

// ownChainRow is a row of this instance's own engine (failover.ReachOwn).
func ownChainRow(name string, numCtx int) backends.Backend {
	b := ptChainRow(name, numCtx)
	b.Locality = backends.LocalityLocal
	return b
}

// fullTarget gives b's origin one slot on acq's dispatcher and holds it for
// the test: a Next on b is refused (it would block), as on a full engine.
func fullTarget(t *testing.T, acq *ptAcquirer, b backends.Backend) {
	t.Helper()
	o, err := dispatch.NormalizeOrigin(b.Host)
	if err != nil {
		t.Fatal(err)
	}
	acq.d.UpdatePolicy(dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{o: {Slots: 1}}})
	l, _, err := acq.d.Acquire(context.Background(), dispatch.Request{Target: dispatch.Target{Origin: b.Host}, Class: dispatch.ClassBackground, Role: "chat", DeadlineIn: time.Minute})
	if err != nil {
		t.Fatalf("hold %s: %v", b.Name, err)
	}
	t.Cleanup(l.Release)
}

// peerEnd names the end of a walk: "200:<row>", "429" (an admission refusal:
// a full row), "500", "504" (a stop at a row), "400:<row>@<window>" (the
// window answer: that row's refusal, naming that window; 0 names none).
func peerEnd(served *backends.Backend, err error, script map[string]ptStep) string {
	if served != nil {
		return "200:" + served.Name
	}
	switch {
	case IsAdmissionError(err):
		return "429"
	case errors.Is(err, context.DeadlineExceeded):
		return "504"
	}
	var se *httpx.StatusError
	if errors.As(err, &se) && se.Code == 500 {
		return "500"
	}
	for name, s := range script {
		if s.err != nil && errors.Is(err, s.err) {
			return fmt.Sprintf("400:%s@%d", name, OverWindow(err))
		}
	}
	return "other: " + err.Error()
}

// The cases of review P746 (T1, T5, T7, T10 on the walk; R1, R3, R4, R5 on the
// route) with the window the peer names: A's chain is the ctx row to B
// (declared 200000), A's own small engine (window 2000) and, where named,
// A's large row (window 1000000), which serves. Where the peer's window lies
// below the small engine's, that engine may hold the prompt and is asked: a
// full one ends the walk with 429, a 500 or a timeout ends it there — the
// answer the same chain gives without the ctx row before it. Where the
// peer's window covers it, the small engine is passed over, as after an
// engine's refusal at that window, and the large row serves (F1), or the
// window answer is the peer's 400 (F2).
func TestWalkAPeerRefusalCountsAtTheWindowItNames(t *testing.T) {
	timeout := ptStep{err: fmt.Errorf("llm: %w", context.DeadlineExceeded)}
	fivehundred := ptStep{err: fmt.Errorf("llm: %w", &httpx.StatusError{Code: 500, Body: "boom"})}
	cases := []struct {
		name  string
		named int    // the window the peer's refusal names (0: none)
		small string // full, 500, timeout, ok, refuses
		large bool   // A's large row behind, which serves
		want  string
		calls []string
	}{
		{"T1/R4: the window the peer names lies below a full small engine", 1000, "full", true, "429", []string{"peer"}},
		{"T1/R4: the peer's window covers the full small engine", 2000, "full", true, "200:large", []string{"peer", "large"}},
		{"T1/R4: a peer that names no window, a full small engine", 0, "full", true, "429", []string{"peer"}},
		{"T5/R5: below a small engine that answers 500", 1000, "500", true, "500", []string{"peer", "small"}},
		{"T5/R5: covering a small engine that answers 500", 2000, "500", true, "200:large", []string{"peer", "large"}},
		{"T7: below a small engine that times out", 1000, "timeout", false, "504", []string{"peer", "small"}},
		{"T7: covering a small engine that times out", 2000, "timeout", false, "400:peer@2000", []string{"peer"}},
		{"R1: below a full small engine, nothing behind", 1000, "full", false, "429", []string{"peer"}},
		{"R1: covering a full small engine, nothing behind", 2000, "full", false, "400:peer@2000", []string{"peer"}},
		{"R3: below a small engine that answers 500, nothing behind", 1000, "500", false, "500", []string{"peer", "small"}},
		{"R3: covering a small engine that answers 500, nothing behind", 2000, "500", false, "400:peer@2000", []string{"peer"}},
		{"the peer refused below its declared window: the small engine serves", 1000, "ok", false, "200:small", []string{"peer", "small"}},
		{"a peer that names no window: the small engine serves", 0, "ok", false, "200:small", []string{"peer", "small"}},
		{"the small engine refuses as well: the large row serves", 1000, "refuses", true, "200:large", []string{"peer", "small", "large"}},
		{"a window above the declared one: the rows up to it are passed over", 300000, "ok", true, "200:large", []string{"peer", "large"}},
		{"a window above every row's: the peer's refusal answers", 2000000, "ok", true, "400:peer@2000000", []string{"peer"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			peer, small, large := peerChainRow("peer", 200000), ownChainRow("small", 2000), ownChainRow("large", 1000000)
			chain := []backends.Backend{peer, small}
			if c.large {
				chain = append(chain, large)
			}
			script := map[string]ptStep{"peer": peerRefusal(c.named)}
			switch c.small {
			case "500":
				script["small"] = fivehundred
			case "timeout":
				script["small"] = timeout
			case "refuses":
				script["small"] = ptStep{err: fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400, Body: "too long for small"})}
			}
			acq := newPTAcquirer(t)
			if c.small == "full" {
				fullTarget(t, acq, small)
			}
			w, served, _, err := ptRun(t, acq, chain, ptRules, script)
			if got := peerEnd(served, err, script); got != c.want || !slices.Equal(w.calls, c.calls) {
				t.Errorf("got %s calls %v, want %s calls %v (err %v)", got, w.calls, c.want, c.calls, err)
			}
		})
	}
}

// The window a peer names is the peer's word: believed from a ctx row only,
// for a refusal the window rule binds, and only as a window a row can have.
// A value that is no window counts as none (the small engine is asked and
// serves); a row of another provider class refuses at its own window
// whatever its body says; an error event inside a stream names it as an
// error status does.
func TestWalkAPeerNamedWindowIsTrustedOnlyAsAWindow(t *testing.T) {
	refusal := func(over string) ptStep {
		return ptStep{err: fmt.Errorf("llm: %w", &httpx.StatusError{Code: 400,
			Body: `{"error":{"message":"m","type":"invalid_request_error","param":null,"code":"context_length_exceeded","over_window":` + over + `}}`})}
	}
	for _, c := range []struct {
		name string
		row  backends.Backend
		step ptStep
		want string
	}{
		{"a window", peerChainRow("peer", 200000), refusal("2000"), "400:peer@2000"},
		{"zero", peerChainRow("peer", 200000), refusal("0"), "200:small"},
		{"negative", peerChainRow("peer", 200000), refusal("-2000"), "200:small"},
		{"null", peerChainRow("peer", 200000), refusal("null"), "200:small"},
		{"a string", peerChainRow("peer", 200000), refusal(`"2000"`), "200:small"},
		{"a fraction", peerChainRow("peer", 200000), refusal("2000.5"), "200:small"},
		{"an exponent", peerChainRow("peer", 200000), refusal("2e3"), "200:small"},
		{"over any row's window", peerChainRow("peer", 200000), refusal("2147483648"), "200:small"},
		{"over int64", peerChainRow("peer", 200000), refusal("9223372036854775808"), "200:small"},
		{"an object", peerChainRow("peer", 200000), refusal(`{"n":2000}`), "200:small"},
		{"the largest window a row can have", peerChainRow("peer", 200000), refusal("2147483647"), "400:peer@2147483647"},
		{"a 404 that names a window", peerChainRow("peer", 200000),
			ptStep{err: fmt.Errorf("llm: %w", &httpx.StatusError{Code: 404, Body: `{"error":{"code":"model_not_found","over_window":2000}}`})}, "200:small"},
		{"an engine whose body names a window: its own counts", ownChainRow("peer", 1000), refusal("2000"), "200:small"},
		{"an openrouter row whose body names a window", routerChainRow("peer", 0), refusal("2000"), "200:small"},
		{"an error event inside a stream", peerChainRow("peer", 200000),
			ptStep{err: &StreamError{Code: "context_length_exceeded", Message: "m", OverWindow: json.RawMessage("2000")}}, "400:peer@2000"},
		{"an error event inside a stream without a window", peerChainRow("peer", 200000),
			ptStep{err: &StreamError{Code: "context_length_exceeded", Message: "m"}}, "200:small"},
	} {
		t.Run(c.name, func(t *testing.T) {
			script := map[string]ptStep{"peer": c.step}
			_, served, _, err := ptRun(t, newPTAcquirer(t), []backends.Backend{c.row, ownChainRow("small", 2000)}, ptRules, script)
			if got := peerEnd(served, err, script); got != c.want {
				t.Errorf("got %s, want %s (err %v)", got, c.want, err)
			}
		})
	}
}

// The window answer names the window it was decided at (OverWindow), for the
// route to send on: an engine's refusal at its window, the check's proof, a
// peer's named window; the refusal of a row of unknown window names none.
func TestWalkWindowAnswerNamesItsWindow(t *testing.T) {
	for _, c := range []struct {
		name   string
		rules  WalkRules
		chain  []backends.Backend
		script map[string]ptStep
		want   int
	}{
		{"an engine's refusal", ptRules, []backends.Backend{ptChainRow("engine", 1000)}, map[string]ptStep{"engine": {status: 400}}, 1000},
		{"the check", overWindowRules(), []backends.Backend{ptChainRow("small", 1000)}, nil, 1000},
		{"a peer's named window", ptRules, []backends.Backend{peerChainRow("peer", 500)}, map[string]ptStep{"peer": peerRefusal(4000)}, 4000},
		{"a row of unknown window", ptRules, []backends.Backend{ptChainRow("open", 0)}, map[string]ptStep{"open": {status: 400}}, 0},
		{"a peer that names none", ptRules, []backends.Backend{peerChainRow("peer", 500)}, map[string]ptStep{"peer": peerRefusal(0)}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, served, _, err := ptRun(t, newPTAcquirer(t), c.chain, c.rules, c.script)
			if served != nil || err == nil {
				t.Fatalf("served %v err %v, want a window answer", served, err)
			}
			if got := OverWindow(err); got != c.want {
				t.Errorf("OverWindow = %d, want %d (err %v)", got, c.want, err)
			}
		})
	}
}

// A ctx row's refusal that names a window above the one declared for the row
// is believed — the rows up to it are passed over, and a walk that ends there
// answers 400 — so the operator gets one WARN line per such answer (review
// point 3 on #746): the row, the declared and the named window, numbers only,
// no byte of the answer. A named window at or below the declared one, none, a
// ctx row without a declared window and a row of another provider class log
// nothing.
func TestWalkWarnsOncePerPeerAnswerThatNamesAWindowAboveItsDeclaredOne(t *testing.T) {
	const msg = `msg="llm: gateway ctx row names a window above the one declared for it"`
	stream := ptStep{err: &StreamError{Code: "context_length_exceeded", Message: "m", OverWindow: json.RawMessage("300000")}}
	for _, c := range []struct {
		name   string
		chain  []backends.Backend
		script map[string]ptStep
		end    string
		lines  []string // the attributes of each WARN line after msg
	}{
		{"above the declared window, the walk goes on",
			[]backends.Backend{peerChainRow("peer", 200000), ownChainRow("large", 1000000)},
			map[string]ptStep{"peer": peerRefusal(300000)}, "200:large",
			[]string{"role=chat backend=peer num_ctx=200000 over_window=300000"}},
		{"above every row's window: the walk ends with the peer's refusal",
			[]backends.Backend{peerChainRow("peer", 200000), ownChainRow("small", 2000)},
			map[string]ptStep{"peer": peerRefusal(2000000)}, "400:peer@2000000",
			[]string{"role=chat backend=peer num_ctx=200000 over_window=2000000"}},
		{"an error event inside a stream",
			[]backends.Backend{peerChainRow("peer", 200000), ownChainRow("large", 1000000)},
			map[string]ptStep{"peer": stream}, "200:large",
			[]string{"role=chat backend=peer num_ctx=200000 over_window=300000"}},
		{"two peers, each above its own declaration: one line per answer",
			[]backends.Backend{peerChainRow("peer", 100000), peerChainRow("peer2", 200000), ownChainRow("large", 1000000)},
			map[string]ptStep{"peer": peerRefusal(150000), "peer2": peerRefusal(300000)}, "200:large",
			[]string{"role=chat backend=peer num_ctx=100000 over_window=150000", "role=chat backend=peer2 num_ctx=200000 over_window=300000"}},
		{"at the declared window",
			[]backends.Backend{peerChainRow("peer", 200000), ownChainRow("large", 1000000)},
			map[string]ptStep{"peer": peerRefusal(200000)}, "200:large", nil},
		{"below the declared window",
			[]backends.Backend{peerChainRow("peer", 200000), ownChainRow("small", 2000)},
			map[string]ptStep{"peer": peerRefusal(1000)}, "200:small", nil},
		{"no window named",
			[]backends.Backend{peerChainRow("peer", 200000), ownChainRow("small", 2000)},
			map[string]ptStep{"peer": peerRefusal(0)}, "200:small", nil},
		{"a ctx row without a declared window",
			[]backends.Backend{peerChainRow("peer", 0), ownChainRow("large", 1000000)},
			map[string]ptStep{"peer": peerRefusal(300000)}, "200:large", nil},
		{"an engine whose body names a window above its own",
			[]backends.Backend{ownChainRow("peer", 1000), ownChainRow("large", 1000000)},
			map[string]ptStep{"peer": peerRefusal(300000)}, "200:large", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := &pinLogBuffer{}
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			defer slog.SetDefault(prev)
			_, served, _, err := ptRun(t, newPTAcquirer(t), c.chain, ptRules, c.script)
			if got := peerEnd(served, err, c.script); got != c.end {
				t.Errorf("end %s, want %s (err %v)", got, c.end, err)
			}
			var lines []string
			for _, l := range strings.Split(logs.String(), "\n") {
				if !strings.Contains(l, msg) {
					continue
				}
				if !strings.Contains(l, "level=WARN") || strings.Contains(l, "maximum context length") || strings.Contains(l, "context_length_exceeded") {
					t.Errorf("the line is no WARN or carries bytes of the answer: %s", l)
				}
				lines = append(lines, strings.TrimSpace(l[strings.Index(l, msg)+len(msg):]))
			}
			if !slices.Equal(lines, c.lines) {
				t.Errorf("WARN lines %q, want %q\nlog:\n%s", lines, c.lines, logs.String())
			}
		})
	}
}
