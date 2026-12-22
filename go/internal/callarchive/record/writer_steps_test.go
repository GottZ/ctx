package record

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// TestNoCopyStopsForRoomThatDoesNotCome: a guard verdict's answer needs room
// on a full account, and a web chat over its share holds it. The copies that
// can stop do so only when together they make the room; when they do not (the
// bulk is in a row that waits for the writer, a copy is being written this
// moment, the pipeline would be back at its share first) all of them go on,
// and the verdict alone loses its copy.
func TestNoCopyStopsForRoomThatDoesNotCome(t *testing.T) {
	const kib = 1 << 10
	for _, c := range []struct {
		name            string
		limit           int64
		queued          int // the answer of a row in the queue
		live            []int
		written         int   // the copy of live that is being written (-1: none)
		stopped, wanted []int // of live, those whose copy stops
		verdict         bool  // its copy stops
		announced       int64 // the verdict's Content-Length, then read 4 KiB at a time
		asks            int   // the verdict's answer (0: 300 KiB)
		status          int   // its status (0: 200)
	}{
		{name: "the_bulk_waits_for_the_writer", limit: 1258291, queued: 800 * kib,
			live: []int{4 * kib, 4 * kib, 4 * kib, 4 * kib, 4 * kib, 4 * kib}, written: -1, verdict: true},
		{name: "as_many_as_it_takes_longest_first", limit: 1024 * kib, queued: 512 * kib,
			live: []int{64 * kib, 128 * kib, 128 * kib, 64 * kib, 64 * kib}, written: -1, wanted: []int{1, 2}},
		{name: "the_long_copy_is_being_written", limit: 1024 * kib, queued: 256 * kib,
			live: []int{16 * kib, 512 * kib, 16 * kib, 128 * kib}, written: 1, verdict: true},
		{name: "its_share_comes_first", limit: 600 * kib, queued: 256 * kib,
			live: []int{64 * kib, 64 * kib, 64 * kib}, written: -1, verdict: true},
		{name: "an_announced_answer_is_asked_for_whole", limit: 1056 * kib, queued: 800 * kib,
			live: []int{4 * kib, 4 * kib, 4 * kib, 4 * kib, 4 * kib, 4 * kib}, written: -1, verdict: true, announced: 300 * kib},
		{name: "an_announced_answer_that_fits", limit: 1024 * kib, queued: 512 * kib,
			live: []int{64 * kib, 128 * kib, 128 * kib, 64 * kib, 64 * kib}, written: -1, wanted: []int{1, 2}, announced: 300 * kib},
		{name: "an_announced_answer_alone", limit: 1024 * kib, written: -1, announced: 300 * kib},
		{name: "more_than_its_own_share", limit: 1100 * kib, live: []int{600 * kib}, written: -1, verdict: true, asks: 700 * kib},
		{name: "an_announced_answer_of_many_chunks", limit: 4096 * kib, queued: 1800 * kib,
			live: slices.Repeat([]int{64 * kib}, 28), written: -1, verdict: true, announced: 2300 * kib, asks: 2300 * kib},
		{name: "an_error_answer_is_read_to_its_first_KiB", limit: 1056 * kib, queued: 800 * kib,
			live: []int{4 * kib, 4 * kib, 8 * kib, 4 * kib, 4 * kib, 4 * kib}, written: -1, wanted: []int{2}, announced: 400 * kib, asks: 1 * kib, status: 502},
		{name: "a_length_past_every_account", limit: 1258291, queued: 800 * kib,
			live: []int{4 * kib, 4 * kib}, written: -1, verdict: true, announced: math.MaxInt64},
	} {
		t.Run(c.name, func(t *testing.T) {
			pol := testPolicy()
			pol.Pipelines["web-chat"] = true
			pol.PipelineShare = 0.6
			r := New(Options{Policy: func() Policy { return pol }, AccountBytes: c.limit, MaxQueue: 16, Slots: 1})
			r.running = 1 // the rows stay in the queue
			if c.queued > 0 {
				q := stream(t, r, callOf("web-chat"), c.queued)
				if q.teeOff {
					t.Fatal("setup: the queued row's copy found no room")
				}
				q.Done(int64(c.queued), true)
			}
			var live []*tapAttempt
			for i, n := range c.live {
				a := stream(t, r, callOf("web-chat"), n)
				if a.teeOff {
					t.Fatalf("setup: copy %d found no room", i)
				}
				live = append(live, a)
			}
			if c.written >= 0 {
				live[c.written].mu.Lock()
			}
			v := stream(t, r, callOf("guard-verdict"), 0)
			if c.announced > 0 {
				v.Response(cmp.Or(c.status, 200), [][2]string{{"Content-Length", strconv.FormatInt(c.announced, 10)}})
				for n := cmp.Or(c.asks, 300*kib); n > 0; n -= 4 * kib {
					_, _ = v.Write(make([]byte, min(n, 4*kib)))
				}
				if !c.verdict && c.status == 0 && v.row.respCap != 300*kib {
					t.Errorf("the copy of an answer of %d B books %d B", 300*kib, v.row.respCap)
				}
			} else {
				_, _ = v.Write(make([]byte, cmp.Or(c.asks, 300*kib)))
			}
			if c.written >= 0 {
				live[c.written].mu.Unlock()
			}
			for i, a := range live {
				if a.teeOff {
					c.stopped = append(c.stopped, i)
				}
			}
			if !slices.Equal(c.stopped, c.wanted) || v.teeOff != c.verdict {
				t.Errorf("copies %v stopped, the verdict's %v; want %v and %v", c.stopped, v.teeOff, c.wanted, c.verdict)
			}
			if n := r.Stats().TeeOffMemory; n != int64(len(c.stopped))+int64(btoi(v.teeOff)) {
				t.Errorf("tee_off_memory %d, want one per copy that stopped", n)
			}
			for _, a := range append(live, v) {
				a.Done(int64(a.row.respLen), true)
			}
			for _, rw := range r.queue {
				r.release(rw)
			}
			if used, held := r.account.used.Load(), len(r.copies.held); used != 0 || held != 0 || len(r.copies.live) != 0 {
				t.Errorf("after the rows: %d B on the account, %d pipelines and %d attempts with copies; want none", used, held, len(r.copies.live))
			}
		})
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestAnAnswerReadToItsEndIsNotStopped: an answer that was read to its end
// is whole from that moment on, also before its caller closes the body: a
// full account no longer takes its copy for another pipeline's. Three ends:
// the end of the body, the announced length, the end event the reader names
// while the server holds the body open.
func TestAnAnswerReadToItsEndIsNotStopped(t *testing.T) {
	const size = 700 << 10
	answer := bytes.Repeat([]byte("s"), size)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/length" {
			w.Header().Set("Content-Length", strconv.Itoa(size))
		}
		_, _ = w.Write(answer)
		if q.URL.Path == "/held" {
			w.(http.Flusher).Flush()
			<-release
		}
	}))
	defer srv.Close()
	defer close(release)
	for _, end := range []string{"/eof", "/length", "/held"} {
		pol := testPolicy()
		pol.Pipelines["web-chat"] = true
		pol.PipelineShare = 0.6
		r := New(Options{Policy: func() Policy { return pol }, AccountBytes: 1 << 20, MaxQueue: 4, Slots: 1})
		r.running = 1 // the rows stay in the queue
		httpx.SetTap(r)
		defer httpx.SetTap(nil)
		ctx := callarchive.WithCall(context.Background(), callOf("web-chat"))
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+end, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := httpx.DoRetryOnce(srv.Client(), req, []byte("{}"), httpx.WireOpenAIChatStream)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(resp.Body, make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		switch end {
		case "/eof":
			if n, err := resp.Body.Read(make([]byte, 1)); n != 0 || err != io.EOF {
				t.Fatalf("the end of the body: %d B, %v", n, err)
			}
		case "/held":
			httpx.StreamEnded(resp.Body)
		}
		v := stream(t, r, callOf("guard-verdict"), 0)
		_, _ = v.Write(make([]byte, 400<<10))
		_ = resp.Body.Close()
		v.Done(400<<10, true)
		if len(r.queue) != 2 {
			t.Fatalf("%s: %d rows, want two", end, len(r.queue))
		}
		if rw := r.queue[0]; rw.call.Pipeline != "web-chat" || !rw.complete || rw.teeOff || rw.respLen != size {
			t.Errorf("%s: the answer read to its end: pipeline %s complete %v copy stopped %v, %d B; want it whole", end, rw.call.Pipeline, rw.complete, rw.teeOff, rw.respLen)
		}
	}
}

// TestNoRoomFromACopyThatEnded: an attempt that ended while makeRoom looked
// for room is a row of the queue. What it holds does not count as room and its
// copy does not stop: the next longest one makes the room.
func TestNoRoomFromACopyThatEnded(t *testing.T) {
	pol := testPolicy()
	pol.Pipelines["web-chat"] = true
	pol.PipelineShare = 0.6
	r := New(Options{Policy: func() Policy { return pol }, AccountBytes: 900 << 10, MaxQueue: 4, Slots: 1})
	r.running = 1 // the rows stay in the queue
	ended := stream(t, r, callOf("web-chat"), 500<<10)
	next := stream(t, r, callOf("web-chat"), 200<<10)
	ended.Done(500<<10, true)
	r.copies.live[ended] = struct{}{} // as makeRoom saw it before the end
	v := stream(t, r, callOf("guard-verdict"), 0)
	_, _ = v.Write(make([]byte, 300<<10))
	if v.teeOff || !next.teeOff {
		t.Errorf("the verdict's copy stopped %v, the running one %v; want the running one alone", v.teeOff, next.teeOff)
	}
	if !ended.row.complete || ended.row.teeOff || ended.row.respLen != 500<<10 || r.Stats().TeeOffMemory != 1 {
		t.Errorf("the ended one: whole %v, stopped %v, %d B, tee_off_memory %d; want it as it was", ended.row.complete, ended.row.teeOff, ended.row.respLen, r.Stats().TeeOffMemory)
	}
}

// TestRoomIsMadeWhileCopiesRun: copies of three pipelines grow, end and take
// room from each other on a small account, all at once. Nobody waits for
// anybody for good, every attempt leaves its one row, a row says it is whole
// exactly when its copy did not stop, and everything is given back.
func TestRoomIsMadeWhileCopiesRun(t *testing.T) {
	const attempts, account = 240, 256 << 10
	pol := testPolicy()
	pol.Pipelines["web-chat"], pol.Pipelines["gateway-chat"] = true, true
	pol.PipelineShare = 0.4
	r := New(Options{Policy: func() Policy { return pol }, AccountBytes: account, MaxQueue: attempts, Slots: 1})
	r.running = 1 // the rows stay in the queue
	var wg sync.WaitGroup
	for i := range attempts {
		pipeline := []string{"web-chat", "gateway-chat", "guard-verdict"}[i%3]
		wg.Go(func() {
			at := r.Begin(callarchive.WithCall(context.Background(), callOf(pipeline)), httpx.WireOpenAIChatStream, "/", []byte("{}"))
			if at == nil {
				t.Error("not admitted")
				return
			}
			var length [][2]string
			writes := 1 + i%16
			if i%2 == 0 {
				length = [][2]string{{"Content-Length", strconv.Itoa(writes * 4096)}}
			}
			at.Response(200, length)
			for range writes {
				_, _ = at.(*tapAttempt).Write(make([]byte, 4096))
				runtime.Gosched()
			}
			at.Done(int64(writes*4096), true)
		})
	}
	wg.Wait()
	if len(r.queue) != attempts {
		t.Errorf("%d rows of %d attempts", len(r.queue), attempts)
	}
	for _, rw := range r.queue {
		if rw.complete == rw.teeOff {
			t.Errorf("%s: complete %v, copy stopped %v", rw.call.Pipeline, rw.complete, rw.teeOff)
		}
		r.release(rw)
	}
	if used, rows := r.account.used.Load(), r.account.rows.Load(); used != 0 || rows != 0 || len(r.copies.held) != 0 || len(r.copies.live) != 0 {
		t.Errorf("after the rows: %d B on the account, %d B of rows, %d pipelines and %d attempts with copies; want none",
			used, rows, len(r.copies.held), len(r.copies.live))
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
