package record

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/httpx"
)

// callOf is testCall of a pipeline.
func callOf(pipeline string) *callarchive.Call {
	c := testCall("s1")
	c.Pipeline = pipeline
	return c
}

// stream begins an attempt of c and copies n bytes of its answer.
func stream(t *testing.T, r *Recorder, c *callarchive.Call, n int) *tapAttempt {
	t.Helper()
	at := r.Begin(callarchive.WithCall(context.Background(), c), httpx.WireOpenAIChatStream, "/v1/chat/completions", []byte(`{}`))
	if at == nil {
		t.Fatalf("%s: not admitted", c.Pipeline)
	}
	a := at.(*tapAttempt)
	a.Response(200, nil)
	for ; n > 0; n -= min(n, 4096) {
		_, _ = a.Write(bytes.Repeat([]byte("s"), min(n, 4096)))
	}
	return a
}

// TestAFullAccountMakesRoomForAnotherPipeline (#741 point 3): the streams of
// one pipeline fill the memory account; a guard verdict's answer still gets
// its copy: the longest copy of the pipeline over its share stops, the
// others go on. The pipeline over its share gets no room that way, neither
// does one that would pass its own share, and while nobody else needs it a
// pipeline uses the whole account. Everything is given back at the end.
func TestAFullAccountMakesRoomForAnotherPipeline(t *testing.T) {
	const limit = 1 << 20
	pol := testPolicy()
	pol.Pipelines["web-chat"] = true
	pol.PipelineShare = 0.6
	r := New(Options{Policy: func() Policy { return pol }, AccountBytes: limit, MaxQueue: 16, Slots: 1})
	r.running = 1 // the rows stay in the queue
	// A copy's chunks double: these hold 128, 512 and 128 KiB.
	short := stream(t, r, callOf("web-chat"), 120<<10)
	long := stream(t, r, callOf("web-chat"), 500<<10)
	third := stream(t, r, callOf("web-chat"), 120<<10)
	if short.teeOff || long.teeOff || third.teeOff {
		t.Fatal("setup: one pipeline alone could not use the account")
	}
	before := r.account.used.Load()
	if before <= limit*6/10 {
		t.Fatalf("setup: the account holds %d B of %d", before, limit)
	}
	verdict := stream(t, r, callOf("guard-verdict"), 300<<10)
	if verdict.teeOff || verdict.row.respLen != 300<<10 {
		t.Errorf("the verdict's copy stopped at the account the streams filled")
	}
	if !long.teeOff || short.teeOff || third.teeOff {
		t.Errorf("stopped: long %v short %v third %v; want the longest stream alone", long.teeOff, short.teeOff, third.teeOff)
	}
	// The streams' pipeline fills the account again and gets nothing from
	// the verdict's, which is within its share.
	greedy := stream(t, r, callOf("web-chat"), 2*limit)
	if !greedy.teeOff || verdict.teeOff {
		t.Errorf("a pipeline over its share: its copy stopped %v, the verdict's %v; want its own alone", greedy.teeOff, verdict.teeOff)
	}
	for _, a := range []*tapAttempt{short, long, third, verdict, greedy} {
		a.Done(int64(a.row.respLen), true)
	}
	if len(r.copies.live) != 0 {
		t.Errorf("%d attempts still count as copying", len(r.copies.live))
	}
	for _, rw := range r.queue {
		if rw.complete == rw.teeOff {
			t.Errorf("%s: complete %v, copy stopped %v", rw.call.Pipeline, rw.complete, rw.teeOff)
		}
		r.release(rw)
	}
	if used, rows, held := r.account.used.Load(), r.account.rows.Load(), len(r.copies.held); used != 0 || rows != 0 || held != 0 {
		t.Errorf("after the rows: %d B on the account, %d B of rows, %d pipelines with copies; want none", used, rows, held)
	}
}

// TestNoRoomWithoutAShare: with archive.pipeline_share 0 (no share of its
// own) or 1 no pipeline is over its share, and a full account stops the copy
// that needs room, as it did.
func TestNoRoomWithoutAShare(t *testing.T) {
	for _, share := range []float64{0, 1} {
		pol := testPolicy()
		pol.Pipelines["web-chat"] = true
		pol.PipelineShare = share
		r := New(Options{Policy: func() Policy { return pol }, AccountBytes: 1 << 20, MaxQueue: 4, Slots: 1})
		r.running = 1
		s := stream(t, r, callOf("web-chat"), 500<<10)
		v := stream(t, r, callOf("guard-verdict"), 300<<10)
		if s.teeOff || !v.teeOff {
			t.Errorf("share %v: stream stopped %v, verdict stopped %v; want the later copy stopped", share, s.teeOff, v.teeOff)
		}
	}
}

// TestRetryAfterARefusedFirstSend (#698 point 7): the first send of an
// attempt finds the budget full, httpx sends it again after a transport
// error, and that one is admitted: its row is a retry's.
func TestRetryAfterARefusedFirstSend(t *testing.T) {
	pol := testPolicy()
	r := New(Options{Policy: func() Policy { return pol }})
	for _, withAttempt := range []bool{false, true} {
		ctx := callarchive.WithCall(context.Background(), testCall("s1"))
		if withAttempt {
			ctx = callarchive.WithAttempt(ctx, &callarchive.Attempt{Backend: "b"})
		}
		pol.MaxBytes = 1
		r.budget.base["guard-verdict"] = 1
		if at := r.Begin(ctx, httpx.WireOpenAIChat, "/", []byte("{}")); at != nil {
			t.Fatal("setup: admitted beside a full budget")
		}
		pol.MaxBytes = 1 << 30
		at := r.Begin(ctx, httpx.WireOpenAIChat, "/", []byte("{}"))
		if at == nil {
			t.Fatal("the second send was not admitted")
		}
		if !at.(*tapAttempt).row.retry {
			t.Errorf("attempt context %v: the second send of the attempt says retry = false", withAttempt)
		}
	}
}

// TestSettleWaitsForOpenAttempts (#698 point 9): an attempt that has begun
// and not ended is waited for, and its row is written; one that never ends
// is named by the error.
func TestSettleWaitsForOpenAttempts(t *testing.T) {
	pol := testPolicy()
	r := New(Options{Policy: func() Policy { return pol }})
	at := r.Begin(callarchive.WithCall(context.Background(), testCall("s1")), httpx.WireOpenAIChat, "/", []byte("{}"))
	short, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := r.Settle(short); err == nil || !strings.Contains(err.Error(), "1 attempt(s) open and 0 row(s)") {
		t.Fatalf("Settle beside an open attempt: %v, want its error to count it", err)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		at.Failed("canceled")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.Settle(ctx); err != nil {
		t.Fatal(err)
	}
	// No pool: the writer handled the row and counted it as failed.
	if s := r.Stats(); s.Failed != 1 {
		t.Errorf("stats %+v: Settle returned before the attempt's row was handled", s)
	}
}

// TestAPanicGivesTheBookingsBack (#698 point 4): a panic while the row is
// compressed, one in the settings read after it and one in its insert leave
// nothing on the memory account and nothing in flight on the budget.
func TestAPanicGivesTheBookingsBack(t *testing.T) {
	for _, c := range []struct {
		name  string
		after int // policy reads that succeed
		setup func(*Recorder)
	}{
		{"in the compression", 1 << 30, func(r *Recorder) { r.enc = nil }},
		{"in the settings read", 1, func(*Recorder) {}},
		{"in the insert", 1 << 30, func(*Recorder) {}}, // there is no pool
	} {
		t.Run(c.name, func(t *testing.T) {
			pol, reads := testPolicy(), 0
			r := New(Options{Policy: func() Policy {
				if reads++; reads > c.after {
					panic("policy")
				}
				return pol
			}, Slots: 1})
			c.setup(r)
			at := r.Begin(callarchive.WithCall(context.Background(), testCall("s1")), httpx.WireOpenAIChat, "/", make([]byte, 9000))
			at.Sent([]httpx.SentRequest{{Method: "POST", Target: "/", Header: [][2]string{{"Host", "h"}}}})
			w := at.Response(200, [][2]string{{"Content-Type", "application/json"}})
			_, _ = w.Write(make([]byte, 9000))
			at.Done(9000, true)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := r.Settle(ctx); err != nil {
				t.Fatal(err)
			}
			if r.cnt.failed.Load() != 1 {
				t.Fatalf("failed %d, want the row lost to the panic", r.cnt.failed.Load())
			}
			if used, rows, inflight := r.account.used.Load(), r.account.rows.Load(), r.budget.inflight["guard-verdict"]; used != 0 || rows != 0 || inflight != 0 {
				t.Errorf("after the panic: %d B on the account, %d B of rows, %d B in flight on the budget; want none", used, rows, inflight)
			}
		})
	}
}

// TestParkedRowsLeaveHalfTheAccount: rows that wait for a lock hold at most
// half of the memory account; the row that would pass it is dropped and
// counted, and the rows still coming in find their room.
func TestParkedRowsLeaveHalfTheAccount(t *testing.T) {
	pol := testPolicy()
	r := New(Options{Policy: func() Policy { return pol }, AccountBytes: 100_000, MaxQueue: 8, Slots: 1})
	r.running = 1 // nobody tries them again
	aside := func(n int) bool {
		return r.park(&row{call: testCall("s1"), packed: &packed{reqZ: make([]byte, n)}}, "a gate")
	}
	if !aside(30_000) || !aside(20_000) {
		t.Fatal("rows within half of the account found no place")
	}
	if aside(1000) || r.Stats().DroppedQueue != 1 {
		t.Errorf("a row past half of the account: dropped_queue %d, want it dropped", r.Stats().DroppedQueue)
	}
	if used := r.account.used.Load(); used != 50_000 || !r.account.takeRow(50_000) {
		t.Errorf("the account holds %d B beside the parked rows, want 50000 and the other half free", used)
	}
}

// TestRowHeadersKeepWhatJSONCannot (#698 points 21, 22, 23): a header value
// that is no UTF-8, or holds a NUL, keeps its bytes as base64; a head that
// was cut says so; the answer of a redirecting hop is in its request, held
// to the level of archive.headers like every other header.
func TestRowHeadersKeepWhatJSONCannot(t *testing.T) {
	sent := []httpx.SentRequest{
		{Method: "POST", Target: "/old", Header: [][2]string{{"X-Raw", "caf\xe9"}, {"X-Text", "café"}}, Answer: &httpx.HopAnswer{Status: 307,
			Header: [][2]string{{"Location", "/new"}, {"Set-Cookie", "sid=1"}}}},
		{Method: "POST", Target: "/new", Header: [][2]string{{"Host", "h"}}, HeadCut: true},
	}
	resp := [][2]string{{"X-Raw", "a\x00b"}, {"X-Raw", "plain"}}
	all := rowHeaders(callarchive.HeadersAll, sent, resp)
	const wantReq = `[{"method":"POST","target":"/old","headers":[["X-Raw",{"base64":"Y2Fm6Q=="}],["X-Text","café"]],` +
		`"answer":{"status":307,"headers":{"Location":["/new"],"Set-Cookie":["sid=1"]}}},` +
		`{"method":"POST","target":"/new","headers":[["Host","h"]],"head_cut":true}]`
	if string(all.request) != wantReq {
		t.Errorf("request_headers\n\t%s\nwant\n\t%s", all.request, wantReq)
	}
	if want := `{"X-Raw":[{"base64":"YQBi"},"plain"]}`; string(all.response) != want {
		t.Errorf("headers %s, want %s", all.response, want)
	}
	if len(all.credential) != 1 || all.credential[0] != "Set-Cookie" {
		t.Errorf("credential_headers %v, want the hop's Set-Cookie", all.credential)
	}
	less := rowHeaders(callarchive.HeadersNoCredentials, sent, nil)
	var got []sentJSON
	if err := json.Unmarshal(less.request, &got); err != nil {
		t.Fatal(err)
	}
	if v, ok := got[0].Answer.Headers["Set-Cookie"]; !ok || v != nil || len(less.withheld) != 1 || less.withheld[0] != "Set-Cookie" {
		t.Errorf("no-credentials: Set-Cookie of the hop %v, withheld %v; want null and its name", v, less.withheld)
	}
	if none := rowHeaders(callarchive.HeadersNone, sent, resp); none.request != nil || none.response != nil {
		t.Error("none keeps a header")
	}
}
