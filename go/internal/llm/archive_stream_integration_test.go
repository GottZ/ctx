//go:build integration

// The call archive (#680 layer 2) on the stream wires: the tee over the SSE
// bytes the reader read keeps them byte for byte on each stream wire
// (against a backend that echoes its key), up to where the client stopped
// reading or cancelled, and many long streams in parallel stay within the
// archive's memory account — the tees beyond it stop and mark their rows.
//
//	go test -tags=integration ./internal/llm/ -run TestArchiveStream -count=1 -v
package llm_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/llm"
)

// recordWebChat adds web-chat to the fixture's pipelines.
func (f *archFix) recordWebChat() {
	p := *f.pol.Load()
	pipes := map[string]bool{"web-chat": true}
	for k, v := range p.Pipelines {
		pipes[k] = v
	}
	p.Pipelines = pipes
	f.pol.Store(&p)
}

// streamCallCtx is a web chat call of a caller of tenant with home scope,
// in group, and its attempt on row.
func streamCallCtx(tenant, home, group string, row backends.Backend, opts llm.Options) context.Context {
	c := callarchive.NewCall("web-chat")
	c.Group = group
	c.Scopes = []string{home}
	c.HomeScope, c.HomeTenant = home, tenant
	c.Sensitivity = string(backends.SensInternal)
	c.Caller = "key-stream"
	return llm.StreamAttempt(callarchive.WithCall(context.Background(), c), row, 0, "m", opts)
}

type streamRow struct {
	wire, path     string
	status         int
	complete       bool
	respBytes      int
	req, resp      []byte
	respNull       bool
	reqHeaders     []map[string]any
	headers        map[string]any
	attempt        int
	backend, model string
	decodeThinking any
	decodeCaller   any
}

func (f *archFix) streamRows(t *testing.T, group string) []streamRow {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT wire, path, coalesce(status, 0), response_complete,
	    coalesce(response_bytes, 0), request_z, response_z, coalesce(request_headers, '[]'::jsonb), coalesce(headers, '{}'::jsonb),
	    coalesce(attempt, -1), coalesce(backend_name, ''), coalesce(model, ''), decode->'thinking_on', decode->'caller'
	  FROM context_call_archive WHERE group_id = $1::uuid ORDER BY created_at, id`, group)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []streamRow
	for rows.Next() {
		var r streamRow
		var reqZ, respZ []byte
		if err := rows.Scan(&r.wire, &r.path, &r.status, &r.complete, &r.respBytes, &reqZ, &respZ, &r.reqHeaders, &r.headers,
			&r.attempt, &r.backend, &r.model, &r.decodeThinking, &r.decodeCaller); err != nil {
			t.Fatal(err)
		}
		r.respNull = respZ == nil
		r.req, r.resp = unzst(t, reqZ), unzst(t, respZ)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// sseServer serves frames to every request, flushing each; after the frame
// at hold (when hold >= 0) it waits for release before it sends the rest.
// It keeps the bodies it received and the bytes it sent.
type sseServer struct {
	srv     *httptest.Server
	served  sync.WaitGroup
	mu      sync.Mutex
	got     [][]byte
	sent    [][]byte
	release chan struct{}
}

func newSSEServer(t *testing.T, frames func(r *http.Request) []string, hold int, header func(w http.ResponseWriter, r *http.Request)) *sseServer {
	t.Helper()
	s := &sseServer{release: make(chan struct{})}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.served.Add(1)
		defer s.served.Done()
		body, _ := io.ReadAll(r.Body)
		fs := frames(r)
		w.Header().Set("Content-Type", "text/event-stream")
		if header != nil {
			header(w, r)
		}
		var sent bytes.Buffer
		defer func() {
			s.mu.Lock()
			s.got = append(s.got, body)
			s.sent = append(s.sent, sent.Bytes())
			s.mu.Unlock()
		}()
		for i, fr := range fs {
			if _, err := io.WriteString(w, fr); err != nil {
				return
			}
			sent.WriteString(fr)
			if i == hold || i == len(fs)-1 || i%16 == 0 {
				w.(http.Flusher).Flush()
			}
			if i == hold {
				select {
				case <-s.release:
				case <-r.Context().Done():
					return
				}
			}
		}
	}))
	t.Cleanup(func() {
		s.releaseAll()
		s.srv.Close()
	})
	return s
}

func (s *sseServer) releaseAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.release:
	default:
		close(s.release)
	}
}

// only is the one call the backend served, once its handler returned (the
// client has the answer before the handler does).
func (s *sseServer) only(t *testing.T) (got, sent []byte) {
	t.Helper()
	s.served.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.got) != 1 {
		t.Fatalf("the backend served %d calls, want 1", len(s.got))
	}
	return s.got[0], s.sent[0]
}

func openAIFrame(content, pad string) string {
	return fmt.Sprintf("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}],\"pad\":%q}\n\n", content, pad)
}

func openAIEnd() []string {
	return []string{
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
		": keep-alive comment\n\n",
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":5}}\n\n",
		"data: [DONE]\n\n",
	}
}

func anthropicFrames(first string, n int, pad string) []string {
	fs := []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s\",\"usage\":{\"input_tokens\":9}}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
		fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", first),
	}
	for i := range n {
		fs = append(fs, fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\" %d %s\"}}\n\n", i, pad))
	}
	return append(fs,
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
}

func chatMsgs() []llm.ChatMsg {
	return []llm.ChatMsg{{Role: "system", Content: "You are the ctx assistant."}, {Role: "user", Content: "Was steht im Block?"}}
}

// keyOf is the key the request carried: the bearer of Authorization, or
// x-api-key.
func keyOf(r *http.Request) string {
	if k := r.Header.Get("X-Api-Key"); k != "" {
		return k
	}
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// TestArchiveStreamWiresAreByteEqual is acceptance 2 of #680 for the stream
// wires: a web chat call over each protocol a backend row can have (the
// OpenAI wire, an Ollama row — which streams over the same /v1 wire — and
// the Messages API) leaves one row whose request is the body the backend
// received and whose response is every byte it sent, the stream read to
// its end event and marked whole. Each answer runs over several chunks of
// the copy. The backend echoes the key it got into the stream and into a
// response header; the row holds the key in the request headers, in the
// stream and in the response headers — nothing is blanked.
func TestArchiveStreamWiresAreByteEqual(t *testing.T) {
	const key = "sk-stream-archive-0123456789abcdef"
	f := newArchFix(t)
	f.recordWebChat()
	pad := strings.Repeat("p", 900)
	cases := []struct {
		name, wire, path string
		protocol         backends.Protocol
		frames           func(r *http.Request) []string
	}{
		{"openai", "openai-chat-stream", "/v1/chat/completions", backends.ProtocolOpenAI, func(r *http.Request) []string {
			fs := []string{openAIFrame("key "+keyOf(r), "")}
			for i := range 60 {
				fs = append(fs, openAIFrame(fmt.Sprintf(" %d", i), pad))
			}
			return append(fs, openAIEnd()...)
		}},
		{"ollama", "openai-chat-stream", "/v1/chat/completions", backends.ProtocolOllama, func(r *http.Request) []string {
			fs := []string{openAIFrame("key "+keyOf(r), "")}
			for i := range 60 {
				fs = append(fs, openAIFrame(fmt.Sprintf(" %d", i), pad))
			}
			return append(fs, openAIEnd()...)
		}},
		{"anthropic", "anthropic-stream", "/v1/messages", backends.ProtocolAnthropic, func(r *http.Request) []string {
			return anthropicFrames("key "+keyOf(r), 60, pad)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// The backend holds its body open after the end event, so the
			// reader cannot have read the end of the body when it stops:
			// the row is whole only because the reader said it read the
			// stream to its end (httpx.StreamEnded).
			last := len(c.frames(httptest.NewRequest(http.MethodPost, "/", nil))) - 1
			srv := newSSEServer(t, c.frames, last, func(w http.ResponseWriter, r *http.Request) { w.Header().Set("X-Echo-Key", keyOf(r)) })
			row := backends.Backend{ID: c.name, Name: c.name, Host: srv.srv.URL, Protocol: c.protocol, Model: "m",
				Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleChat}, APIKey: key, APIKeyRef: "stream-" + c.name,
				ProviderClass: backends.ProviderGeneric}
			group := callarchive.NewID()
			opts := llm.Options{Temperature: 0.7, NumPredict: 64, Caller: "web-chat"}
			res, err := llm.ChatStreamBackend(streamCallCtx(f.a, "al-a1", group, row, opts), row, "m", chatMsgs(), nil, opts, 30*time.Second, nil)
			if err != nil {
				t.Fatalf("ChatStreamBackend: %v", err)
			}
			if !strings.HasPrefix(res.Content, "key "+key) {
				t.Fatalf("the answer %.40q does not start with the echoed key", res.Content)
			}
			srv.releaseAll()
			f.settle(t)
			rows := f.streamRows(t, group)
			if len(rows) != 1 {
				t.Fatalf("%d rows, want 1", len(rows))
			}
			r := rows[0]
			got, sent := srv.only(t)
			if r.wire != c.wire || r.path != c.path || r.status != 200 {
				t.Errorf("wire %q path %q status %d, want %q %q 200", r.wire, r.path, r.status, c.wire, c.path)
			}
			if !bytes.Equal(r.req, got) {
				t.Errorf("request_z is not the body the backend received:\n got %s\nwant %s", r.req, got)
			}
			if !bytes.Equal(r.resp, sent) || r.respBytes != len(sent) {
				t.Errorf("response_z (%d B, response_bytes %d) is not the %d B the backend sent", len(r.resp), r.respBytes, len(sent))
			}
			if len(sent) <= 16<<10 {
				t.Fatalf("the stream is %d B, too short to run over several chunks", len(sent))
			}
			if !r.complete {
				t.Error("a stream read to its end event is not marked whole")
			}
			if r.attempt != 0 || r.backend != c.name || r.model != "m" || r.decodeCaller != "web-chat" || r.decodeThinking != false {
				t.Errorf("attempt %d backend %q model %q decode caller %v thinking %v", r.attempt, r.backend, r.model, r.decodeCaller, r.decodeThinking)
			}
			if !bytes.Contains(r.resp, []byte(key)) {
				t.Error("the stream that echoes the key does not hold it")
			}
			if vs, _ := r.headers["X-Echo-Key"].([]any); len(vs) != 1 || vs[0] != key {
				t.Errorf("response header X-Echo-Key = %v, want the key", r.headers["X-Echo-Key"])
			}
			name, value := "Authorization", "Bearer "+key
			if c.protocol == backends.ProtocolAnthropic {
				name, value = "x-api-key", key
			}
			if got := requestHeader(r.reqHeaders, name); got != value {
				t.Errorf("request header %s = %q in the row, want the key", name, got)
			}
		})
	}
}

// requestHeader is the value of name in the first request of a row.
func requestHeader(reqs []map[string]any, name string) string {
	for _, rq := range reqs {
		hs, _ := rq["headers"].([]any)
		for _, h := range hs {
			p, _ := h.([]any)
			if len(p) == 2 && strings.EqualFold(p[0].(string), name) {
				v, _ := p[1].(string)
				return v
			}
		}
	}
	return ""
}

// TestArchiveStreamEndedByTheClient: on each stream wire, a client that
// stops reading — its event handler ends the stream at a frame — or cancels
// its context there leaves a row with every byte it read and no more: the
// backend sent the frames up to that one and then waited, the row holds
// exactly them, says its copy is not whole, and keeps its status.
func TestArchiveStreamEndedByTheClient(t *testing.T) {
	f := newArchFix(t)
	f.recordWebChat()
	pad := strings.Repeat("q", 700)
	delta := func(text string) string {
		return fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", text)
	}
	type wire struct {
		name     string
		protocol backends.Protocol
		frames   []string
		hold     int // the frame the client stops at, after which the backend waits
	}
	var wires []wire
	var oa []string
	for i := range 30 {
		oa = append(oa, openAIFrame(fmt.Sprintf(" %d", i), pad))
	}
	oa = append(oa, openAIFrame("STOP", ""))
	for i := range 30 {
		oa = append(oa, openAIFrame(fmt.Sprintf(" after %d", i), pad))
	}
	wires = append(wires, wire{"openai", backends.ProtocolOpenAI, append(oa, openAIEnd()...), 30})
	an := anthropicFrames("lead", 0, "")
	an = an[:3]
	for i := range 30 {
		an = append(an, delta(fmt.Sprintf(" %d %s", i, pad)))
	}
	hold := len(an)
	an = append(an, delta("STOP"))
	for i := range 30 {
		an = append(an, delta(fmt.Sprintf(" after %d %s", i, pad)))
	}
	an = append(an, anthropicFrames("", 0, "")[3:]...) // content_block_stop, message_delta, message_stop
	wires = append(wires, wire{"anthropic", backends.ProtocolAnthropic, an, hold})
	for _, w := range wires {
		for _, how := range []string{"stops", "cancels"} {
			t.Run(w.name+"/"+how, func(t *testing.T) {
				srv := newSSEServer(t, func(*http.Request) []string { return w.frames }, w.hold, nil)
				row := backends.Backend{ID: "s", Name: "s", Host: srv.srv.URL, Protocol: w.protocol, Model: "m",
					Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleChat}, APIKey: "k", ProviderClass: backends.ProviderGeneric}
				group := callarchive.NewID()
				opts := llm.Options{NumPredict: 64, Caller: "web-chat"}
				ctx, cancel := context.WithCancel(streamCallCtx(f.a, "al-a1", group, row, opts))
				defer cancel()
				errStop := errors.New("the client went away")
				_, err := llm.ChatStreamBackend(ctx, row, "m", chatMsgs(), nil, opts, 30*time.Second, func(ev llm.StreamEvent) error {
					if ev.ContentDelta != "STOP" {
						return nil
					}
					if how == "cancels" {
						cancel()
						return nil
					}
					return errStop
				})
				if err == nil {
					t.Fatal("the stream ended without an error")
				}
				srv.releaseAll()
				f.settle(t)
				rows := f.streamRows(t, group)
				if len(rows) != 1 {
					t.Fatalf("%d rows, want 1", len(rows))
				}
				want := strings.Join(w.frames[:w.hold+1], "")
				r := rows[0]
				if string(r.resp) != want || r.respBytes != len(want) {
					t.Errorf("the row holds %d B (response_bytes %d), want the %d B the client read", len(r.resp), r.respBytes, len(want))
				}
				if r.complete || r.status != 200 {
					t.Errorf("complete %v status %d, want a 200 row whose copy is not whole", r.complete, r.status)
				}
			})
		}
	}
}

// liveHeap is the process's live heap after a full collection.
func liveHeap() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc) //nolint:gosec // G115: a heap size fits int64
}

// rss is the process's resident set from /proc (0 where there is none), for
// the log.
func rss() string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "n/a"
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "VmRSS:") {
			return strings.TrimSpace(strings.TrimPrefix(l, "VmRSS:"))
		}
	}
	return "n/a"
}

// TestArchiveStreamsStayWithinTheAccount is acceptance 3 of #680: many long
// streams in parallel, each longer than its share of the archive's memory
// account and all together three times the account. While every stream is
// held after the bytes its client has read, the process's live heap grows
// by less than the account over the same streams without recording; the
// tees that found no room stopped, gave their copy back and marked their
// rows (response_complete = false, no response), the others hold their
// streams whole. The same streams with an account large enough for all of
// them grow the heap by about what they hold — the measure sees the copies,
// and without the stop the first assertion fails. Every stream reaches its
// client whole in each run. No clock is read: the streams wait at a break
// point until the heap is measured.
func TestArchiveStreamsStayWithinTheAccount(t *testing.T) {
	f := newArchFix(t)
	f.recordWebChat()
	const (
		streams = 48
		account = 16 << 20
	)
	// The backend writes each stream from one shared frame and keeps
	// nothing of it: what the process holds while the streams wait is the
	// clients' and the tees', not the test's.
	const frames = 650
	frame := openAIFrame("a", strings.Repeat("r", 1000))
	marker := openAIFrame("M", "")
	tail := append([]string{openAIFrame("b", "")}, openAIEnd()...)
	perStream := frames*len(frame) + len(marker)
	longServer := func(release chan struct{}) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range frames {
				if _, err := io.WriteString(w, frame); err != nil {
					return
				}
				if i%16 == 0 {
					w.(http.Flusher).Flush()
				}
			}
			_, _ = io.WriteString(w, marker)
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			for _, fr := range tail {
				_, _ = io.WriteString(w, fr)
			}
		}))
	}

	run := func(t *testing.T, rec *record.Recorder, group string) (growth int64, results []*llm.StreamResult) {
		t.Helper()
		record.Install(rec)
		release := make(chan struct{})
		srv := longServer(release)
		defer srv.Close()
		row := backends.Backend{ID: "long", Name: "long", Host: srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m",
			Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleChat}}
		opts := llm.Options{NumPredict: 64, Caller: "web-chat"}
		before := liveHeap()
		var plateau, done sync.WaitGroup
		plateau.Add(streams)
		done.Add(streams)
		results = make([]*llm.StreamResult, streams)
		errs := make([]error, streams)
		for i := range streams {
			go func() {
				defer done.Done()
				marked := false
				res, err := llm.ChatStreamBackend(streamCallCtx(f.a, "al-a1", group, row, opts), row, "m", chatMsgs(), nil, opts, 2*time.Minute,
					func(ev llm.StreamEvent) error {
						if ev.ContentDelta == "M" && !marked {
							marked = true
							plateau.Done()
						}
						return nil
					})
				if !marked {
					plateau.Done()
				}
				results[i], errs[i] = res, err
			}()
		}
		plateau.Wait()
		growth = liveHeap() - before
		t.Logf("%s: live heap +%d KiB with every stream held (VmRSS %s)", t.Name(), growth>>10, rss())
		close(release)
		done.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("stream %d: %v", i, err)
			}
		}
		sctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := rec.Settle(sctx); err != nil {
			t.Fatal(err)
		}
		return growth, results
	}
	newRec := func(acct int64) *record.Recorder {
		return record.New(record.Options{Pool: f.pool, Version: "test", AccountBytes: acct, Policy: func() record.Policy { return *f.pol.Load() }})
	}
	t.Cleanup(func() { record.Install(nil) })

	off := *f.pol.Load()
	off.Record = false
	f.pol.Store(&off)
	without, _ := run(t, newRec(account), callarchive.NewID())
	on := off
	on.Record = true
	f.pol.Store(&on)

	rec := newRec(account)
	group := callarchive.NewID()
	with, results := run(t, rec, group)
	want := len(results[0].Content)
	for i, res := range results {
		if res == nil || len(res.Content) != want {
			t.Fatalf("stream %d did not reach its client whole", i)
		}
	}
	rows := f.streamRows(t, group)
	stopped, whole := 0, 0
	for _, r := range rows {
		switch {
		case r.complete && !r.respNull && r.respBytes > perStream:
			whole++
		case !r.complete && r.respNull && r.status == 200:
			stopped++
		default:
			t.Errorf("a row neither whole nor stopped: complete %v response NULL %v, %d B", r.complete, r.respNull, r.respBytes)
		}
	}
	t.Logf("account %d KiB, %d streams of %d KiB each: %d rows whole, %d stopped; growth with recording +%d KiB, without +%d KiB",
		account>>10, streams, perStream>>10, whole, stopped, with>>10, without>>10)
	if len(rows) != streams || stopped == 0 || whole == 0 || int64(stopped) != rec.Stats().TeeOffMemory {
		t.Errorf("%d rows (%d whole, %d stopped, tee_off_memory %d), want %d rows, some of each", len(rows), whole, stopped, rec.Stats().TeeOffMemory, streams)
	}
	if extra := with - without; extra >= account {
		t.Errorf("recording grew the live heap by %d KiB over the run without it, the account is %d KiB", extra>>10, account>>10)
	}

	// The same streams with room for all of them: the copies show in the
	// heap — the measure is not blind.
	all, _ := run(t, newRec(1<<30), callarchive.NewID())
	if extra := all - without; extra < int64(streams*perStream*9/10) {
		t.Errorf("with room for every copy the live heap grew by %d KiB over the run without recording, want at least the %d KiB the copies hold",
			extra>>10, streams*perStream*9/10>>10)
	}
}
