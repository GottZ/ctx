package oai_test

// The answer of a walk that ran out of rows through the real routes (#732):
// the route answers by the attempt the walk names — the failure of a row
// that could still take the prompt, read against such rows only — not by
// the last attempt. Chat (non-stream and stream), embeddings and rerank map
// the walk's end the same way. A row that failed for a reason only an
// operator heals is ruled out, a looping row only next to a window answer
// (#732 point 5).

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/oai"
)

// refuseContext answers 400 with an engine's context-length text.
func refuseContext(w http.ResponseWriter, window int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = fmt.Fprintf(w, `{"error":{"message":"This model's maximum context length is %d tokens."}}`, window)
}

// failWith answers status with a Retry-After of retryAfter seconds.
func failWith(w http.ResponseWriter, status int, retryAfter string) {
	w.Header().Set("Retry-After", retryAfter)
	w.WriteHeader(status)
}

// Three rows in every order: narrow (window 500) is rate limited with a short
// Retry-After, open (unknown window) answers 503 with a long one, engine
// (window 1000) refuses the prompt. narrow is ruled out by the floor the
// refusal sets, so the answer is open's: 503 upstream_unavailable with its
// Retry-After — never the refusal (point 6), never narrow's Retry-After.
func TestChatWalkEndAnswersByTheOpenRow(t *testing.T) {
	type spec struct {
		name    string
		numCtx  int
		respond func(w http.ResponseWriter, _ *http.Request)
	}
	specs := []spec{
		{"narrow", 500, func(w http.ResponseWriter, _ *http.Request) { failWith(w, http.StatusTooManyRequests, "1") }},
		{"open", 0, func(w http.ResponseWriter, _ *http.Request) { failWith(w, http.StatusServiceUnavailable, "9") }},
		{"engine", 1000, func(w http.ResponseWriter, _ *http.Request) { refuseContext(w, 1000) }},
	}
	orders := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	for _, stream := range []string{"", `,"stream":true`} {
		for _, order := range orders {
			var rows []backends.Backend
			var names []string
			for pos, j := range order {
				u := newUpstream(t, answerSGLang)
				u.setRespond(specs[j].respond)
				rows = append(rows, floorRow(u, specs[j].name, 30-10*pos, specs[j].numCtx, false))
				names = append(names, specs[j].name)
			}
			r := newChatRig(t, rows, 4, 1)
			a := r.post(t, wordsBody("chat", 1500, stream))
			code, _, _ := a.envelope(t)
			if a.status != http.StatusServiceUnavailable || code != oai.CodeUpstreamUnavailable || a.header.Get("Retry-After") != "9" {
				t.Errorf("stream=%q order %v: %d %s Retry-After %q, want 503 upstream_unavailable with open's Retry-After 9",
					stream, names, a.status, a.body, a.header.Get("Retry-After"))
			}
		}
	}
}

// endFault is a row's answer at the end of a walk that a retry of the client
// does not get past (#732 point 5): ctx's credentials for the row (auth), its
// account (billing), the provider's routing for the model (no_providers), or
// a loop of the request through the row. Each carries a Retry-After the
// answer must not take when the row is ruled out.
type endFault struct {
	name     string
	provider string // the row's provider class; "" keeps the helper's
	status   int
	body     string
	loop     bool
}

var endFaults = []endFault{
	{name: "auth", status: http.StatusUnauthorized, body: `{"error":{"message":"invalid api key","type":"authentication_error"}}`},
	{name: "billing", status: http.StatusPaymentRequired, body: `{"error":{"message":"insufficient credits"}}`},
	{name: "router", provider: backends.ProviderOpenRouter, status: http.StatusNotFound,
		body: `{"error":{"message":"No allowed providers are available for the selected model.","code":404}}`},
	{name: "loop", status: http.StatusLoopDetected, body: `{"error":{"code":"federation_loop","message":"loop"}}`, loop: true},
}

func (f endFault) respond(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "7")
	w.WriteHeader(f.status)
	_, _ = io.WriteString(w, f.body)
}

// endPartner is the other row of the chain: it refuses the prompt at window
// 1000 (a window answer), does not know the model (404), or fails with its
// own credentials.
type endPartner struct {
	name    string
	numCtx  int
	refuses bool
	respond func(w http.ResponseWriter)
}

var endPartners = []endPartner{
	{name: "engine", numCtx: 1000, refuses: true, respond: func(w http.ResponseWriter) { refuseContext(w, 1000) }},
	{name: "lost", respond: func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"message":"model not found"}}`)
	}},
	{name: "keyless", respond: func(w http.ResponseWriter) { failWith(w, http.StatusUnauthorized, "3") }},
}

// endWantFor is the answer of [fault, partner] in either order: beside a
// window answer every such row is ruled out ⇒ 400 context_length_exceeded
// without a Retry-After; else a looping row stays open ⇒ 508
// federation_loop (the instance before passes the row by, F-W10); else the
// rows' own failure ⇒ 503 upstream_unavailable, as before.
func endWantFor(f endFault, p endPartner) (int, string) {
	switch {
	case p.refuses:
		return http.StatusBadRequest, oai.CodeContextLengthExceeded
	case f.loop:
		return http.StatusLoopDetected, oai.CodeFederationLoop
	}
	return http.StatusServiceUnavailable, oai.CodeUpstreamUnavailable
}

// endMismatch says how a route's answer differs from want ("" when not).
func endMismatch(status int, code, retryAfter string, wantStatus int, wantCode string) string {
	if status != wantStatus || code != wantCode {
		return fmt.Sprintf("%d %s, want %d %s", status, code, wantStatus, wantCode)
	}
	if wantStatus == http.StatusBadRequest && retryAfter != "" {
		return fmt.Sprintf("Retry-After %q on the window answer: a ruled-out row's", retryAfter)
	}
	return ""
}

// The chat route (with and without stream), every fault next to every
// partner in both orders (#732 point 5). Changed from #735: a looping row
// next to a refusal answered 508 (TestChatWalkEndAnswersTheLoopOfTheOpenRow
// pinned it); a row of the three classes next to a refusal answered 503; a
// looping row next to a row with failing credentials answered 503.
func TestChatWalkEndRulesOutRowsARetryCannotHeal(t *testing.T) {
	for _, f := range endFaults {
		for _, p := range endPartners {
			for _, stream := range []string{"", `,"stream":true`} {
				for _, faultFirst := range []bool{true, false} {
					fu, pu := newUpstream(t, answerSGLang), newUpstream(t, answerSGLang)
					fu.setRespond(func(w http.ResponseWriter, _ *http.Request) { f.respond(w) })
					pu.setRespond(func(w http.ResponseWriter, _ *http.Request) { p.respond(w) })
					pf, pp := 20, 10
					if !faultFirst {
						pf, pp = 10, 20
					}
					fr := floorRow(fu, f.name, pf, 0, false)
					if f.provider != "" {
						fr.ProviderClass = f.provider
					}
					r := newChatRig(t, []backends.Backend{fr, floorRow(pu, p.name, pp, p.numCtx, false)}, 4, 1)
					a := r.post(t, wordsBody("chat", 1500, stream))
					code, _, _ := a.envelope(t)
					ws, wc := endWantFor(f, p)
					if msg := endMismatch(a.status, code, a.header.Get("Retry-After"), ws, wc); msg != "" {
						t.Errorf("%s beside %s, stream=%q, %s first: %s (%s)", f.name, p.name, stream, map[bool]string{true: f.name, false: p.name}[faultFirst], msg, a.body)
					}
				}
			}
		}
	}
}

// The embeddings route maps the same ends.
func TestEmbedWalkEndRulesOutRowsARetryCannotHeal(t *testing.T) {
	for _, f := range endFaults {
		for _, p := range endPartners {
			for _, faultFirst := range []bool{true, false} {
				fe, pe := newEmbedEngine(t, 8), newEmbedEngine(t, 8)
				fe.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool { f.respond(w); return true })
				pe.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool { p.respond(w); return true })
				pf, pp := 20, 10
				if !faultFirst {
					pf, pp = 10, 20
				}
				fr, pr := fe.row(f.name, backends.ProtocolOpenAI, pf), pe.row(p.name, backends.ProtocolOpenAI, pp)
				pr.NumCtx = p.numCtx
				if f.provider != "" {
					fr.ProviderClass = f.provider
				}
				rig := newEmbedRig(t, []backends.Backend{fr, pr}, 2, 1)
				a := rig.postEmbed(t, embedBody("emb", []string{"x"}))
				code, _, _ := a.envelope(t)
				ws, wc := endWantFor(f, p)
				if msg := endMismatch(a.status, code, a.header.Get("Retry-After"), ws, wc); msg != "" {
					t.Errorf("%s beside %s, %s first: %s (%s)", f.name, p.name, map[bool]string{true: f.name, false: p.name}[faultFirst], msg, a.body)
				}
			}
		}
	}
}

// The rerank route maps the same ends.
func TestRerankWalkEndRulesOutRowsARetryCannotHeal(t *testing.T) {
	for _, f := range endFaults {
		for _, p := range endPartners {
			for _, faultFirst := range []bool{true, false} {
				fe, pe := newRerankEngine(t), newRerankEngine(t)
				fe.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ rerankCall) bool { f.respond(w); return true })
				pe.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ rerankCall) bool { p.respond(w); return true })
				pf, pp := 20, 10
				if !faultFirst {
					pf, pp = 10, 20
				}
				fr, pr := fe.row(f.name, pf), pe.row(p.name, pp)
				pr.NumCtx = p.numCtx
				if f.provider != "" {
					fr.ProviderClass = f.provider
				}
				rig := newRerankRig(t, []backends.Backend{fr, pr}, 2, 1)
				a := rig.postRerank(t, "/v1/rerank", rerankBody("rr", "q", []string{"d1", "d2"}))
				code, _, _ := a.envelope(t)
				ws, wc := endWantFor(f, p)
				if msg := endMismatch(a.status, code, a.header.Get("Retry-After"), ws, wc); msg != "" {
					t.Errorf("%s beside %s, %s first: %s (%s)", f.name, p.name, map[bool]string{true: f.name, false: p.name}[faultFirst], msg, a.body)
				}
			}
		}
	}
}

// The embeddings route: open (unknown window) fails, engine (window 1000)
// refuses — in both orders the answer is open's 503.
func TestEmbedWalkEndAnswersByTheOpenRow(t *testing.T) {
	for _, openFirst := range []bool{true, false} {
		open, engine := newEmbedEngine(t, 8), newEmbedEngine(t, 8)
		open.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool {
			failWith(w, http.StatusServiceUnavailable, "9")
			return true
		})
		engine.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool {
			refuseContext(w, 1000)
			return true
		})
		po, pe := 20, 10
		if !openFirst {
			po, pe = 10, 20
		}
		ro, re := open.row("open", backends.ProtocolOpenAI, po), engine.row("engine", backends.ProtocolOpenAI, pe)
		ro.NumCtx, re.NumCtx = 0, 1000
		rig := newEmbedRig(t, []backends.Backend{ro, re}, 2, 1)
		a := rig.postEmbed(t, embedBody("emb", []string{"x"}))
		if code, _, _ := a.envelope(t); a.status != http.StatusServiceUnavailable || code != oai.CodeUpstreamUnavailable {
			t.Errorf("open first %v: %d %s, want 503 upstream_unavailable (the open row may take the input on a retry)", openFirst, a.status, a.body)
		}
	}
}

// Every row of the embeddings chain refuses the input: the answer is the
// refusal at the largest known window, and its param names the inputs THAT
// row refused — engine's block of one input, not the two of the row of
// unknown window the walk asked last.
func TestEmbedWalkEndRefusalNamesItsOwnBlock(t *testing.T) {
	engine, open := newEmbedEngine(t, 8), newEmbedEngine(t, 8)
	engine.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool {
		refuseContext(w, 1000)
		return true
	})
	open.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ []string) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"input rejected"}}`)
		return true
	})
	re, ro := engine.row("engine", backends.ProtocolOpenAI, 20), open.row("open", backends.ProtocolOpenAI, 10)
	re.NumCtx, ro.NumCtx = 1000, 0
	rig := newEmbedRig(t, []backends.Backend{re, ro}, 2, 1)
	// engine takes one input per block, open two.
	rig.disp.UpdatePolicy(dispatch.Policy{Targets: map[string]dispatch.TargetPolicy{
		re.Host: {Slots: 2, InternalReserved: 1}, ro.Host: {Slots: 3, InternalReserved: 1},
	}})
	a := rig.postEmbed(t, embedBody("emb", []string{"x", "y"}))
	code, param, _ := a.envelope(t)
	if a.status != http.StatusBadRequest || code != oai.CodeContextLengthExceeded || param != "input[0]" {
		t.Fatalf("%d %s (param %q), want 400 context_length_exceeded for input[0]: engine's refusal of its own block", a.status, a.body, param)
	}
	if c := engine.allCalls(); len(c) != 1 || len(c[0]) != 1 {
		t.Fatalf("engine calls %v, want one block of one input", c)
	}
	if c := open.allCalls(); len(c) != 1 || len(c[0]) != 2 {
		t.Fatalf("open calls %v, want one block of two inputs", c)
	}
}

// The rerank route maps the walk's end as chat does.
func TestRerankWalkEndAnswersByTheOpenRow(t *testing.T) {
	for _, openFirst := range []bool{true, false} {
		open, engine := newRerankEngine(t), newRerankEngine(t)
		open.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ rerankCall) bool {
			failWith(w, http.StatusServiceUnavailable, "9")
			return true
		})
		engine.setRespond(func(w http.ResponseWriter, _ *http.Request, _ int64, _ rerankCall) bool {
			refuseContext(w, 1000)
			return true
		})
		po, pe := 20, 10
		if !openFirst {
			po, pe = 10, 20
		}
		ro, re := open.row("open", po), engine.row("engine", pe)
		ro.NumCtx, re.NumCtx = 0, 1000
		rig := newRerankRig(t, []backends.Backend{ro, re}, 2, 1)
		a := rig.postRerank(t, "/v1/rerank", rerankBody("rr", "q", []string{"d1", "d2"}))
		if code, _, _ := a.envelope(t); a.status != http.StatusServiceUnavailable || code != oai.CodeUpstreamUnavailable {
			t.Errorf("open first %v: %d %s, want 503 upstream_unavailable (the open row may take the documents on a retry)", openFirst, a.status, a.body)
		}
	}
}

// instanceB mounts an instance B on an HTTP server: its engine (window
// 1000) refuses a prompt over its window, and its other row answers as f
// does (for f.loop the row back to the instance before, a ctx row). It
// returns B's rig and the ctx row to B that the instance before carries,
// declared with window declared and priority prio.
func instanceB(t *testing.T, f endFault, faultFirst bool, declared, prio int) (*chatRig, backends.Backend) {
	t.Helper()
	engB, other := newUpstream(t, answerSGLang), newUpstream(t, answerSGLang)
	engB.setRespond(func(w http.ResponseWriter, _ *http.Request) { refuseContext(w, 1000) })
	other.setRespond(func(w http.ResponseWriter, _ *http.Request) { f.respond(w) })
	pf, pe := 20, 10
	if !faultFirst {
		pf, pe = 10, 20
	}
	row := floorRow(other, f.name, pf, 200000, false)
	if f.provider != "" {
		row.ProviderClass = f.provider
	}
	if f.loop {
		row.NumCtx, row.ProviderClass, row.Locality = 0, backends.ProviderCtx, backends.LocalityLAN
	}
	b := newChatRig(t, []backends.Backend{row, floorRow(engB, "engine-b", pe, 1000, false)}, 4, 1)
	srv := httptest.NewServer(b.router)
	t.Cleanup(srv.Close)
	toB := floorRow(other, "b", prio, declared, false)
	toB.Host, toB.Model, toB.ProviderClass, toB.Locality = srv.URL, "chat", backends.ProviderCtx, backends.LocalityLAN
	return b, toB
}

// bAnswered is the code of B's last answer, from the row B wrote for it.
func bAnswered(b *chatRig) string {
	rows := b.rows.all()
	if len(rows) == 0 || rows[len(rows)-1].Err == nil {
		return ""
	}
	return rows[len(rows)-1].Err.Code
}

// Two instances that carry each other as a fallback (#732 point 5, C'): A's
// chain is its engine (window 1000) and a ctx row to B, declared with a
// window of 200000; B's chain is its engine (window 1000) and the row back
// to A, which loops (508 federation_loop: A is on the request's path
// already). A prompt over both engines: B answers 400
// context_length_exceeded (its loop is ruled out next to its engine's
// refusal), and A answers the client 400. Before, B answered 508 and A
// passed the 508 on, for a prompt the client can shorten. Every order of
// both chains.
func TestChatWalkEndOfTwoInstancesThatCarryEachOther(t *testing.T) {
	loop := endFaults[len(endFaults)-1]
	for _, engineFirstA := range []bool{true, false} {
		for _, loopFirstB := range []bool{true, false} {
			pe, pb := 20, 10
			if !engineFirstA {
				pe, pb = 10, 20
			}
			b, toB := instanceB(t, loop, loopFirstB, 200000, pb)
			engA := newUpstream(t, answerSGLang)
			engA.setRespond(func(w http.ResponseWriter, _ *http.Request) { refuseContext(w, 1000) })
			a := newChatRig(t, []backends.Backend{floorRow(engA, "engine-a", pe, 1000, false), toB}, 4, 1)
			ans := a.post(t, wordsBody("chat", 1500))
			if code, _, _ := ans.envelope(t); ans.status != http.StatusBadRequest || code != oai.CodeContextLengthExceeded {
				t.Errorf("engine first at A %v, loop first at B %v: %d %s, want 400 context_length_exceeded", engineFirstA, loopFirstB, ans.status, ans.body)
			}
			if got := bAnswered(b); got != oai.CodeContextLengthExceeded {
				t.Errorf("engine first at A %v, loop first at B %v: B answered %q, want %q", engineFirstA, loopFirstB, got, oai.CodeContextLengthExceeded)
			}
		}
	}
}

// B refuses a prompt with a window answer while its larger row failed for a
// reason a retry cannot heal, does not know the model, or loops back to A.
// B's refusal is the end of B's own walk, far below the window A declares
// for its row to B (200000): it names the window B decided at (its engine's,
// 1000), A raises its floor to that one only, so A's own engine of window
// 2000 is still asked and serves the prompt, in either order of A's chain.
// Before, the refusal raised A's floor to 200000 and A answered 400 (a row
// of B that does not know the model did so already before #732 point 5).
func TestChatWalkEndAPeerRefusalLeavesTheOwnRowsOpen(t *testing.T) {
	faults := append(append([]endFault(nil), endFaults...), endFault{name: "lost", status: http.StatusNotFound, body: `{"error":{"message":"model not found"}}`})
	for _, f := range faults {
		for _, peerFirstA := range []bool{true, false} {
			pb, pe := 20, 10
			if !peerFirstA {
				pb, pe = 10, 20
			}
			b, toB := instanceB(t, f, true, 200000, pb)
			engA := newUpstream(t, answerSGLang)
			a := newChatRig(t, []backends.Backend{toB, floorRow(engA, "engine-a", pe, 2000, false)}, 4, 1)
			ans := a.post(t, wordsBody("chat", 1500))
			if ans.status != http.StatusOK || engA.hits.Load() == 0 {
				t.Errorf("%s at B, B first at A %v: %d %.200s (B answered %q, engine-a hits %d), want 200 from A's own engine",
					f.name, peerFirstA, ans.status, ans.body, bAnswered(b), engA.hits.Load())
			}
		}
	}
}
