//go:build integration

package oai_test

// The forced settle's row of a recorded /v1 request and the call archive
// (#680, follow-up point 2 after #772): a request the shutdown settled gets
// its one llmlog row from the writer it registered at its admission
// (registerForcedRow). That row carries the request's archive call id as
// metadata.call_id, the id every archive row of the request's wire calls
// carries, when a wire call was made before the forced settle (chat,
// embeddings, rerank, the call at the backend while the settle runs). A
// request settled before any wire call carries none, and the shutdown's
// lifecycle keeps it from making one afterwards: no archive row, no id. The
// recorder and the recordings are the production ones over a real database
// (newV1Arch); the llmlog row is the one the route hands to Deps.Record.
// The first three subtests set no lifecycle: their request runs on after
// the settle, as one the HTTP drain left running.
//
//	go test -tags=integration ./internal/oai/ -run 'TestArchiveGatewayForced' -count=1 -v

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llmlog"
)

// holdFirst is a backend hook that holds the first request it sees until
// hold closes, after it signalled entered; later requests pass.
type holdFirst struct {
	first   atomic.Bool
	entered chan struct{}
	hold    chan struct{}
}

func newHoldFirst() *holdFirst {
	return &holdFirst{entered: make(chan struct{}, 1), hold: make(chan struct{})}
}

func (h *holdFirst) wait(r *http.Request) {
	if h.first.CompareAndSwap(false, true) {
		h.entered <- struct{}{}
		select {
		case <-h.hold:
		case <-r.Context().Done():
		}
	}
}

func (h *holdFirst) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the backend never saw the request")
	}
}

// force ends r through the shutdown's forced settle and fails the test if
// the route had ended it first.
func force(t *testing.T, r *forcedReservation) {
	t.Helper()
	if !r.force(dispatch.Usage{PromptTokens: 5}) {
		t.Fatal("the forced settle lost against a route that had not ended")
	}
}

// waitAnswer is the answer on done, at most 20 s away.
func waitAnswer(t *testing.T, done <-chan chatAnswer) chatAnswer {
	t.Helper()
	select {
	case a := <-done:
		return a
	case <-time.After(20 * time.Second):
		t.Fatal("the request did not end")
	}
	return chatAnswer{}
}

// checkRowCallIDs: each llmlog row names its request's recording; every
// archive row grouped with that recording carries the llmlog row's
// metadata.call_id, and a row without an archive row carries none — a
// call_id names the archive call of the request's wire calls, never one
// without a row. forced is the number of rows the forced settle wrote
// (usage estimated, finish aborted).
func checkRowCallIDs(t *testing.T, arch []archRow, llmRows []llmlog.GatewayRow, forced int) {
	t.Helper()
	n := 0
	for i, row := range llmRows {
		if row.Gateway.Usage == llmlog.UsageEstimated && row.Gateway.Finish == llmlog.FinishAborted {
			n++
		}
		if !row.Recorded || row.RecordingID == "" {
			t.Errorf("llmlog row %d names no recording: %+v", i, row)
			continue
		}
		id, _ := row.Telemetry.Metadata["call_id"].(string)
		grouped := 0
		for _, a := range arch {
			if a.groupID != row.RecordingID {
				continue
			}
			grouped++
			if id == "" || a.callID != id {
				t.Errorf("llmlog row %d (usage %q) has metadata.call_id %q, its archive row (attempt %d) call_id %q",
					i, row.Gateway.Usage, id, a.try, a.callID)
			}
		}
		if grouped == 0 && id != "" {
			t.Errorf("llmlog row %d (usage %q) has metadata.call_id %q and no archive row grouped with its recording %q",
				i, row.Gateway.Usage, id, row.RecordingID)
		}
	}
	if n != forced {
		t.Errorf("%d rows written by the forced settle, want %d (rows %+v)", n, forced, llmRows)
	}
}

// holdOpen is the production recording store whose first Open waits for
// release after it signalled entered: a request held after its admission
// and before its first wire call (the route opens its recording there), as
// a handler the HTTP drain left running. The store's own statement runs
// without the request's cancel, so the request goes on to its dial check.
type holdOpen struct {
	llmlog.Recordings
	first   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (h *holdOpen) Open(ctx context.Context, q llmlog.RecordedRequest) error {
	if h.first.CompareAndSwap(false, true) {
		h.entered <- struct{}{}
		<-h.release
	}
	return h.Recordings.Open(context.WithoutCancel(ctx), q)
}

func TestArchiveGatewayForcedRowCarriesTheCallID(t *testing.T) {
	f := newV1Arch(t, record.Options{})
	rec := withRecordings(llmlog.Recordings{Pool: f.pool})

	// A chat request whose wire call is in flight when the shutdown settles
	// it: the archive row of that call and the forced row carry one id.
	t.Run("chat", func(t *testing.T) {
		h := newHoldFirst()
		c := newCapture(t, func(w http.ResponseWriter, r *http.Request, _ []byte) []byte {
			h.wait(r)
			out := chatAnswerEcho(w, r)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(out)
			return out
		})
		up := newUpstream(t, "")
		lim := &forcedLimiter{admitted: make(chan *forcedReservation, 1)}
		rig := newChatRig(t, []backends.Backend{keyed(up.row("gw-forced-chat", backends.TrustFull, 10), c)}, 4, 1, rec,
			func(r *chatRig) { r.deps.Limiter = lim })
		rig.ca.Store(f.scoped.auth())
		before := len(f.rows(t))
		done := make(chan chatAnswer, 1)
		go func() {
			done <- rig.post(t, `{"model":"chat","messages":[{"role":"user","content":"settled by the shutdown"}]}`)
		}()
		r := <-lim.admitted
		h.waitEntered(t)
		force(t, r)
		close(h.hold)
		waitAnswer(t, done)
		f.settle(t)
		arch := f.rows(t)[before:]
		if len(arch) != 1 {
			t.Fatalf("%d archive rows, want the wire call's one", len(arch))
		}
		checkRowCallIDs(t, arch, rig.rows.all(), 1)
	})

	// An embeddings request of two blocks, settled while its first block is
	// at the backend: both blocks' archive rows and the forced row carry
	// one id.
	t.Run("embeddings", func(t *testing.T) {
		h := newHoldFirst()
		e := newEmbedEngine(t, 8)
		e.setRespond(func(_ http.ResponseWriter, r *http.Request, _ int64, _ []string) bool {
			h.wait(r)
			return false
		})
		c := captureOf(t, e.srv.Config.Handler)
		lim := &forcedLimiter{admitted: make(chan *forcedReservation, 1)}
		rig := newEmbedRig(t, []backends.Backend{keyed(e.row("gw-forced-embed", backends.ProtocolOpenAI, 10), c)}, 4, 1, rec,
			func(r *chatRig) { r.deps.Limiter = lim })
		rig.ca.Store(f.scoped.auth())
		before := len(f.rows(t))
		done := make(chan chatAnswer, 1)
		go func() { done <- rig.postEmbed(t, embedBody("embsmall", embedInputs(3))) }()
		r := <-lim.admitted
		h.waitEntered(t)
		force(t, r)
		close(h.hold)
		waitAnswer(t, done)
		f.settle(t)
		arch := f.rows(t)[before:]
		if len(arch) != 2 {
			t.Fatalf("%d archive rows, want 2 (one per block)", len(arch))
		}
		checkRowCallIDs(t, arch, rig.rows.all(), 1)
	})

	// A rerank request of two blocks, settled while its first block is at
	// the backend.
	t.Run("rerank", func(t *testing.T) {
		h := newHoldFirst()
		e := newRerankEngine(t)
		e.setRespond(func(_ http.ResponseWriter, r *http.Request, _ int64, _ rerankCall) bool {
			h.wait(r)
			return false
		})
		c := captureOf(t, e.srv.Config.Handler)
		lim := &forcedLimiter{admitted: make(chan *forcedReservation, 1)}
		rig := newRerankRig(t, []backends.Backend{keyed(e.row("gw-forced-rerank", 10), c)}, 4, 1, rec,
			func(r *chatRig) { r.deps.Limiter = lim })
		rig.ca.Store(f.scoped.auth())
		before := len(f.rows(t))
		done := make(chan chatAnswer, 1)
		go func() {
			done <- rig.postRerank(t, "/v1/rerank", rerankBody("rrsmall", "which one", []string{"alpha", "beta", "gamma"}))
		}()
		r := <-lim.admitted
		h.waitEntered(t)
		force(t, r)
		close(h.hold)
		waitAnswer(t, done)
		f.settle(t)
		arch := f.rows(t)[before:]
		if len(arch) != 2 {
			t.Fatalf("%d archive rows, want 2 (one per block)", len(arch))
		}
		checkRowCallIDs(t, arch, rig.rows.all(), 1)
	})

	// A chat request the shutdown settles before its first wire call (held
	// in its recording's open, after the admission) carries no call id: it
	// has no archive call, and it makes no wire call afterwards — the
	// lifecycle ends, its run ends before the dial. In ctxd the lifecycle
	// ends before the HTTP drain and the forced settle comes after it; here
	// the settle comes first, so the request is still held when it does.
	t.Run("chat-settled-before-its-wire-call", func(t *testing.T) {
		c := newCapture(t, func(w http.ResponseWriter, r *http.Request, _ []byte) []byte {
			out := chatAnswerEcho(w, r)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(out)
			return out
		})
		up := newUpstream(t, "")
		lim := &forcedLimiter{admitted: make(chan *forcedReservation, 1)}
		store := &holdOpen{Recordings: llmlog.Recordings{Pool: f.pool}, entered: make(chan struct{}, 1), release: make(chan struct{})}
		lifecycle, shutdown := context.WithCancel(context.Background())
		defer shutdown()
		rig := newChatRig(t, []backends.Backend{keyed(up.row("gw-forced-held", backends.TrustFull, 10), c)}, 4, 1, withRecordings(store),
			func(r *chatRig) { r.deps.Limiter, r.deps.Lifecycle = lim, lifecycle })
		rig.ca.Store(f.scoped.auth())
		before := len(f.rows(t))
		done := make(chan chatAnswer, 1)
		go func() {
			done <- rig.post(t, `{"model":"chat","messages":[{"role":"user","content":"held before the wire"}]}`)
		}()
		r := <-lim.admitted
		select {
		case <-store.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the request never opened its recording")
		}
		force(t, r)
		shutdown()
		close(store.release)
		a := waitAnswer(t, done)
		f.settle(t)
		if got := c.hits.Load(); got != 0 {
			t.Fatalf("the backend saw %d requests after the forced settle and the shutdown, want none (answer %d %s)", got, a.status, a.body)
		}
		if arch := f.rows(t)[before:]; len(arch) != 0 {
			t.Fatalf("%d archive rows, want none", len(arch))
		}
		llmRows := rig.rows.all()
		if len(llmRows) != 1 {
			t.Fatalf("%d llmlog rows, want the forced one alone", len(llmRows))
		}
		checkRowCallIDs(t, nil, llmRows, 1)
	})
}
