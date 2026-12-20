package record

import (
	"context"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/httpx"
)

// TestAnotherCopyLeavesTheRowItsRoom (#770): the response copy of another
// attempt that holds the account's last bytes costs a new attempt its copy,
// never its row. An attempt that begins, or whose client returns, while a
// long stream's copy fills the account keeps its request body and its
// headers and is written, its own copy stopped and marked
// (response_complete = false); the account gets back all of it once both
// rows are handled. Before #770 the request body found no room at Begin, or
// the headers none at Sent, and the whole row was lost (tee_off_memory)
// while the other stream's copy, which a full account only stops, went on.
func TestAnotherCopyLeavesTheRowItsRoom(t *testing.T) {
	body := []byte(`{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	sent := []httpx.SentRequest{{Method: "POST", Target: "/v1/chat/completions", Header: [][2]string{
		{"Host", "backend:8000"}, {"User-Agent", "Go-http-client/1.1"}, {"Accept", "text/event-stream"}}}}
	resp := [][2]string{{"Content-Type", "text/event-stream"}}
	var sentBytes int64
	for _, rq := range sent {
		sentBytes += int64(len(rq.Method)+len(rq.Target)) + pairBytes(rq.Header)
	}
	own := int64(len(body)) + sentBytes + pairBytes(resp) // what one row books besides its copy
	const limit = 256 << 10
	for _, c := range []struct {
		name string
		// begun: the new attempt began before the other copy filled the
		// account (its headers meet the full account), else after (its
		// request body does).
		begun bool
	}{
		{"headers after the account filled", true},
		{"request after the account filled", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := heldRecorder(limit)
			begin := func() *tapAttempt {
				at := r.Begin(callarchive.WithCall(context.Background(), testCall("s1")), httpx.WireOpenAIChatStream, "/v1/chat/completions", body)
				if at == nil {
					return nil
				}
				return at.(*tapAttempt)
			}
			long := begin()
			long.Sent(sent)
			long.Response(200, resp)
			var x *tapAttempt
			if c.begun {
				if x = begin(); x == nil {
					t.Fatal("the new attempt was not admitted on an empty account")
				}
			}
			// The long stream's copy takes the account to 16 bytes below its
			// limit in one chunk: less than any booking of the new row.
			fill := limit - r.account.used.Load() - 16
			_, _ = long.Write(make([]byte, fill))
			if long.teeOff || r.account.used.Load() != limit-16 {
				t.Fatalf("setup: the long copy holds %d B, the account %d B of %d", long.row.respLen, r.account.used.Load(), int64(limit))
			}
			after := own - int64(len(body)) // what the new row books after the fill
			if !c.begun {
				after = own
				if x = begin(); x == nil {
					t.Fatalf("the attempt that began beside a full copy was not admitted: tee_off_memory %d", r.Stats().TeeOffMemory)
				}
			}
			x.Sent(sent)
			x.Response(200, resp)
			_, _ = x.Write(make([]byte, 100))
			x.Done(100, true)
			long.Done(fill, true)
			if len(r.queue) != 2 {
				t.Fatalf("%d rows queued, want both: tee_off_memory %d", len(r.queue), r.Stats().TeeOffMemory)
			}
			var got *row
			for _, q := range r.queue {
				if q != long.row {
					got = q
				}
			}
			if got == nil || len(got.sent) != 1 || len(got.headers) != 1 || string(got.req) != string(body) {
				t.Fatalf("the new row lacks its request or its headers")
			}
			if got.complete || !got.teeOff || got.resp != nil {
				t.Errorf("the new row: complete %v teeOff %v chunks %d, want its copy stopped and marked", got.complete, got.teeOff, len(got.resp))
			}
			if !long.row.complete || long.row.respLen != int(fill) {
				t.Errorf("the long row: complete %v, %d B, want the %d B it copied, whole", long.row.complete, long.row.respLen, fill)
			}
			if s := r.Stats(); s.TeeOffMemory != 1 {
				t.Errorf("tee_off_memory %d, want 1 (the new row's copy)", s.TeeOffMemory)
			}
			if held := r.account.used.Load(); held != limit-16+after {
				t.Errorf("the account holds %d B, want the %d B of the full account and the new row's %d", held, limit-16, after)
			}
			// The writer gives both rows back (no pool: the insert panics
			// after the give and is counted as failed).
			r.running = 0
			for len(r.queue) > 0 {
				rw := r.queue[0]
				r.queue = r.queue[1:]
				r.pending.Add(1)
				r.processSafe(rw)
				r.pending.Add(-1)
			}
			if used := r.account.used.Load(); used != 0 {
				t.Errorf("the account holds %d B after both rows were handled, want 0", used)
			}
		})
	}
}

// TestRowBytesComeBackOnEveryPath (#770): the rows' own share of the
// account comes back on every way a row ends — lost for its headers,
// dropped by a full queue, handled by the writer with its copy whole or
// stopped — as the whole account does. A share left booked would refuse
// the bodies and headers of every later row.
func TestRowBytesComeBackOnEveryPath(t *testing.T) {
	body := []byte(`{"stream":true}`)
	sent := []httpx.SentRequest{{Method: "POST", Target: "/v1/chat/completions", Header: [][2]string{{"Host", "backend:8000"}}}}
	resp := [][2]string{{"Content-Type", "text/event-stream"}}
	attempt := func(t *testing.T, r *Recorder, writes int) {
		t.Helper()
		at := r.Begin(callarchive.WithCall(context.Background(), testCall("s1")), httpx.WireOpenAIChatStream, "/v1/chat/completions", body)
		if at == nil {
			t.Fatal("the attempt was not admitted")
		}
		at.Sent(sent)
		w := at.Response(200, resp)
		for range writes {
			_, _ = w.Write(make([]byte, 4096))
		}
		at.Done(int64(writes*4096), true)
	}
	empty := func(t *testing.T, r *Recorder) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := r.Settle(ctx); err != nil {
			t.Fatal(err)
		}
		if used, rows := r.account.used.Load(), r.account.rows.Load(); used != 0 || rows != 0 {
			t.Errorf("the account holds %d B, %d B of them rows' own, after the row ended; want 0", used, rows)
		}
	}
	pol := testPolicy()
	t.Run("lost for its headers", func(t *testing.T) {
		r := New(Options{Policy: func() Policy { return pol }, AccountBytes: int64(len(body)) + 8})
		attempt(t, r, 0)
		if r.Stats().TeeOffMemory != 1 {
			t.Fatalf("tee_off_memory %d, want the lost row", r.Stats().TeeOffMemory)
		}
		empty(t, r)
	})
	t.Run("dropped by a full queue", func(t *testing.T) {
		r := New(Options{Policy: func() Policy { return pol }, AccountBytes: 1 << 20, MaxQueue: 1, Slots: 1})
		r.running = 1
		r.queue = []*row{{call: testCall("s1")}} // books nothing
		attempt(t, r, 4)
		if r.Stats().DroppedQueue != 1 {
			t.Fatalf("dropped_queue %d, want the dropped row", r.Stats().DroppedQueue)
		}
		r.running, r.queue = 0, nil
		empty(t, r)
	})
	// No pool: the writer gives the account back before the insert, whose
	// panic on the missing pool is recovered and counted as failed.
	t.Run("handled, its copy whole", func(t *testing.T) {
		r := New(Options{Policy: func() Policy { return pol }, AccountBytes: 1 << 20, MaxQueue: 4, Slots: 1})
		attempt(t, r, 16)
		empty(t, r)
	})
	t.Run("handled, its copy stopped", func(t *testing.T) {
		r := New(Options{Policy: func() Policy { return pol }, AccountBytes: 16 << 10, MaxQueue: 4, Slots: 1})
		attempt(t, r, 16)
		if r.Stats().TeeOffMemory != 1 {
			t.Fatalf("tee_off_memory %d, want the stopped copy", r.Stats().TeeOffMemory)
		}
		empty(t, r)
	})
}

// TestRowsFillTheAccountCopiesStop (#770): the rows' own bytes are booked up
// to the limit and no further, and once they fill the account a copy's next
// chunk finds no room — the copies grow only into what everything booked
// leaves, so an account the rows pushed over its limit comes back under it
// as the copies stop.
func TestRowsFillTheAccountCopiesStop(t *testing.T) {
	const limit = 64 << 10
	t.Run("rows up to the limit", func(t *testing.T) {
		r := heldRecorder(limit)
		if !r.account.takeRow(limit) || r.account.takeRow(1) {
			t.Error("the rows' own bytes are not booked up to the limit and no further")
		}
	})
	t.Run("a copy beside rows that fill the account", func(t *testing.T) {
		r := heldRecorder(limit)
		big := make([]byte, limit-1024)
		if at := r.Begin(callarchive.WithCall(context.Background(), testCall("s1")), httpx.WireOpenAIChatStream, "/v1/chat/completions", big); at == nil {
			t.Fatal("a request under the limit was not admitted")
		}
		a := beginAttempt(t, r, []byte(`{"stream":true}`))
		_, _ = a.Write(make([]byte, 100)) // its first chunk (4 KiB) would pass the limit
		if !a.teeOff {
			t.Errorf("the copy booked a chunk beside rows that fill the account: the account holds %d B of %d", r.account.used.Load(), int64(limit))
		}
		if used := r.account.used.Load(); used > limit {
			t.Errorf("the account holds %d B, over its %d", used, int64(limit))
		}
	})
}
