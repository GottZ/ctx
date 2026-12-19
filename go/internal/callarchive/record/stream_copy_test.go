package record

import (
	"bytes"
	"context"
	"runtime"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/httpx"
)

// The response copy of a long stream (#680 layer 2): what it allocates, how
// it stops, and the points where it meets another goroutine.

// heldRecorder is a recorder whose one writer slot is taken: a finished row
// stays in the queue for the test to read.
func heldRecorder(account int64) *Recorder {
	pol := testPolicy()
	r := New(Options{Policy: func() Policy { return pol }, AccountBytes: account, MaxQueue: 4, Slots: 1})
	r.running = 1
	return r
}

func beginAttempt(t *testing.T, r *Recorder, body []byte) *tapAttempt {
	t.Helper()
	at := r.Begin(callarchive.WithCall(context.Background(), testCall("s1")), httpx.WireOpenAIChatStream, "/v1/chat/completions", body)
	if at == nil {
		t.Fatal("the attempt was not admitted")
	}
	a := at.(*tapAttempt)
	a.Response(200, nil)
	return a
}

func joined(chunks [][]byte) []byte {
	var b bytes.Buffer
	for _, c := range chunks {
		b.Write(c)
	}
	return b.Bytes()
}

// TestResponseCopyAllocatesWhatItBooks: a stream copied in reads of 4 KiB
// allocates no more than the chunks it booked — a chunk is allocated once
// and never copied into a larger one (a doubling buffer allocates about
// twice what it ends with and copies all of it at every step) — and its
// unused room stays under its last chunk.
func TestResponseCopyAllocatesWhatItBooks(t *testing.T) {
	r := heldRecorder(1 << 30)
	a := beginAttempt(t, r, []byte(`{"stream":true}`))
	p := bytes.Repeat([]byte("data: {\"x\":1}\n\n"), 4096/16)
	const total = 8<<20 + 100
	var sent bytes.Buffer
	sent.Grow(total)
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	for sent.Len() < total {
		q := p[:min(len(p), total-sent.Len())]
		_, _ = a.Write(q)
		sent.Write(q)
	}
	runtime.ReadMemStats(&m1)
	alloc := m1.TotalAlloc - m0.TotalAlloc
	if limit := uint64(a.row.respCap) + 64<<10; alloc > limit {
		t.Errorf("the copy of %d B allocated %d B, its chunks book %d B", total, alloc, a.row.respCap)
	}
	if !bytes.Equal(joined(a.row.resp), sent.Bytes()) || a.row.respLen != total {
		t.Fatal("the chunks do not hold the bytes written")
	}
	if slack := a.row.respCap - a.row.respLen; slack >= maxChunk || slack >= a.row.respLen {
		t.Errorf("unused room %d B, want under the last chunk (%d B) and under what the copy holds", slack, maxChunk)
	}
	if used := r.account.used.Load(); used != int64(a.row.respCap)+int64(len(a.row.req)) {
		t.Errorf("the account holds %d B, the chunks and the request %d B", used, a.row.respCap+len(a.row.req))
	}
}

// TestResponseCopyStopsAtTheAccount: the chunk that finds no room stops the
// copy for good and gives every chunk back; the row keeps its request,
// says its response is not whole and holds none of it.
func TestResponseCopyStopsAtTheAccount(t *testing.T) {
	body := []byte(`{"stream":true}`)
	r := heldRecorder(int64(len(body)) + 64<<10)
	a := beginAttempt(t, r, body)
	p := bytes.Repeat([]byte("y"), 4096)
	read := 0
	for range 64 {
		_, _ = a.Write(p)
		read += len(p)
	}
	if !a.teeOff || a.row.resp != nil || a.row.respLen != 0 {
		t.Fatalf("teeOff %v, %d chunks, %d B: want the copy stopped and empty", a.teeOff, len(a.row.resp), a.row.respLen)
	}
	if used := r.account.used.Load(); used != int64(len(body)) {
		t.Errorf("the account holds %d B after the stop, want the request's %d", used, len(body))
	}
	a.Done(int64(read), true)
	if len(r.queue) != 1 || r.queue[0].complete || !r.queue[0].teeOff || r.Stats().TeeOffMemory != 1 {
		t.Errorf("%d rows, complete %v, tee_off_memory %d: want one row, not whole", len(r.queue), len(r.queue) == 1 && r.queue[0].complete, r.Stats().TeeOffMemory)
	}
}

// TestTeeStopsWhileTheStreamEnds (a break point): the stream ends — its
// body closed on another goroutine — while the copy is switching itself
// off. The row is finished once, after the switch: not whole, without the
// response, and the account holds the request alone; a read that comes
// after the end copies nothing.
func TestTeeStopsWhileTheStreamEnds(t *testing.T) {
	body := []byte(`{"stream":true}`)
	r := heldRecorder(int64(len(body)) + 8<<10)
	a := beginAttempt(t, r, body)
	p := bytes.Repeat([]byte("z"), 4096)
	_, _ = a.Write(p) // the first chunk (4 KiB)
	_, _ = a.Write(p) // the second (4 KiB): the account is full
	ended := make(chan struct{})
	r.hooks.beforeChunk = func() {
		r.hooks.beforeChunk = nil
		started := make(chan struct{})
		go func() {
			close(started)
			a.Done(int64(3*len(p)), true)
			close(ended)
		}()
		<-started
	}
	_, _ = a.Write(p) // the third finds no room
	<-ended
	if len(r.queue) != 1 {
		t.Fatalf("%d rows queued, want one", len(r.queue))
	}
	q := r.queue[0]
	if q.complete || !q.teeOff || q.resp != nil {
		t.Errorf("complete %v teeOff %v chunks %d: want a row whose copy stopped", q.complete, q.teeOff, len(q.resp))
	}
	if used := r.account.used.Load(); used != int64(len(body)) {
		t.Errorf("the account holds %d B, want the request's %d", used, len(body))
	}
	_, _ = a.Write(p)
	if used := r.account.used.Load(); used != int64(len(body)) || len(r.queue) != 1 {
		t.Errorf("a read after the end booked %d B or queued a row", used-int64(len(body)))
	}
}

// TestCopyAfterTheEndCopiesNothing: the other order — the body is closed
// first, a read that returns after it copies nothing and books nothing.
func TestCopyAfterTheEndCopiesNothing(t *testing.T) {
	body := []byte(`{"stream":true}`)
	r := heldRecorder(1 << 20)
	a := beginAttempt(t, r, body)
	_, _ = a.Write([]byte("data: 1\n\n"))
	a.Done(9, false)
	before := r.account.used.Load()
	_, _ = a.Write(bytes.Repeat([]byte("q"), 8192))
	if r.account.used.Load() != before || len(r.queue) != 1 || r.queue[0].respLen != 9 {
		t.Errorf("a read after the close changed the row or the account")
	}
}

// TestAccountMeetsAnotherBooking (break points between the account's read
// and its compare-and-swap): a booking of another attempt that fills the
// account in that moment makes the copy's take read again and refuse — the
// account is never passed —, and a booking given back in that moment is no
// room for a take that read the account full: it refuses without waiting,
// and nothing stays booked.
func TestAccountMeetsAnotherBooking(t *testing.T) {
	body := []byte(`{"stream":true}`)
	t.Run("filled", func(t *testing.T) {
		r := heldRecorder(int64(len(body)) + 6<<10)
		a := beginAttempt(t, r, body)
		r.account.afterLoad = func() {
			r.account.afterLoad = nil
			if !r.account.take(4 << 10) { // the other attempt books its chunk
				t.Fatal("the other booking found no room")
			}
		}
		_, _ = a.Write(bytes.Repeat([]byte("a"), 100))
		if !a.teeOff {
			t.Error("the copy booked a chunk the account no longer had")
		}
		if used := r.account.used.Load(); used > r.account.limit {
			t.Errorf("the account holds %d B over its %d", used, r.account.limit)
		}
	})
	t.Run("freed", func(t *testing.T) {
		r := heldRecorder(int64(len(body)) + 6<<10)
		if !r.account.take(6 << 10) { // the other attempt holds the rest
			t.Fatal("setup")
		}
		a := beginAttempt(t, r, body)
		r.account.afterLoad = func() {
			r.account.afterLoad = nil
			r.account.give(6 << 10) // the other attempt's row was written
		}
		_, _ = a.Write(bytes.Repeat([]byte("a"), 100))
		if !a.teeOff {
			t.Error("a take that read the account full went on")
		}
		if used := r.account.used.Load(); used != int64(len(body)) {
			t.Errorf("the account holds %d B, want the request's %d", used, len(body))
		}
		b := beginAttempt(t, r, body)
		if _, _ = b.Write(bytes.Repeat([]byte("b"), 100)); b.teeOff {
			t.Error("the room given back is not there for the next copy")
		}
	})
}

// TestResponseEncodingIsTheCopy: a copy of several chunks is compressed
// chunk by chunk into one frame that decodes to the copy; a copy of one
// chunk or none as before; at most opts.Slots encoders are kept.
func TestResponseEncodingIsTheCopy(t *testing.T) {
	r := heldRecorder(1 << 30)
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	chunks := [][]byte{[]byte("data: one\n\n"), bytes.Repeat([]byte("data: two\n\n"), 500), []byte("data: [DONE]\n\n")}
	for _, c := range [][][]byte{nil, chunks[:1], chunks} {
		want := joined(c)
		z := r.encodeResponse(c, len(want))
		got, err := dec.DecodeAll(z, nil)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%d chunks: decoded %d B (%v), want %d B", len(c), len(got), err, len(want))
		}
	}
	for range 3 {
		_ = r.encodeResponse(chunks, len(joined(chunks)))
	}
	if n := len(r.encoders); n > r.opts.Slots {
		t.Errorf("%d encoders kept, at most %d", n, r.opts.Slots)
	}
}

// TestPolicyAdmits: the check a call site asks before it reads anything for
// a call context (callarchive.Admits) is Begin's and the writer's: recording
// on, pipeline and tenant listed, the sensitivity at or below a valid
// ceiling, an unknown one ranking as credentials.
func TestPolicyAdmits(t *testing.T) {
	pol := testPolicy()
	cases := []struct {
		pipeline, tenant, sens string
		want                   bool
	}{
		{"guard-verdict", "t-on", "internal", true},
		{"guard-verdict", "t-on", "personal", true},
		{"guard-verdict", "t-on", "credentials", false},
		{"guard-verdict", "t-on", "", false},
		{"guard-verdict", "t-off", "internal", false},
		{"guard-verdict", "", "internal", false},
		{"web-chat", "t-on", "internal", false},
	}
	for _, c := range cases {
		if got := pol.Admits(c.pipeline, c.tenant, c.sens); got != c.want {
			t.Errorf("Admits(%q, %q, %q) = %v, want %v", c.pipeline, c.tenant, c.sens, got, c.want)
		}
	}
	bad := pol
	bad.MaxSensitivity = "secret"
	off := pol
	off.Record = false
	if bad.Admits("guard-verdict", "t-on", "public") || off.Admits("guard-verdict", "t-on", "public") {
		t.Error("an invalid ceiling or recording off admitted a call")
	}
}
