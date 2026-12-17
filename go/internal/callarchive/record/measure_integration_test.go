//go:build integration

package record_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/httpx"
)

// TestMeasureArchiveOverhead measures what recording adds to a decide-family
// call on the call's path (#677, acceptance 6: p50/p99), and the size of a
// row raw and stored. It reads a captured request and answer per case from
// CTX_ARCHIVE_WIRE_DIR (<case>.req.json, <case>.resp.json — synthetic
// prompts, captured from a serving model; nothing of them enters the
// repository) and is skipped without it. The call is the production read:
// httpx.DoRetryOnce against a local backend, the answer decoded through
// CapBody, the body closed. Rounds alternate without and with the recorder
// (ABBA) so drift of the host falls on both.
//
//	CTX_ARCHIVE_WIRE_DIR=… go test -tags=integration ./internal/callarchive/record/ -run TestMeasureArchiveOverhead -count=1 -v
func TestMeasureArchiveOverhead(t *testing.T) {
	dir := os.Getenv("CTX_ARCHIVE_WIRE_DIR")
	if dir == "" {
		t.Skip("CTX_ARCHIVE_WIRE_DIR not set")
	}
	f := newFixture(t, record.Options{})
	a := f.tenant(t, "arch-m", "arch-m1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true} })

	for _, c := range []struct {
		name string
		n    int
	}{{"verdict", 200}, {"decide", 2000}} {
		req, err := os.ReadFile(filepath.Join(dir, c.name+".req.json"))
		if err != nil {
			t.Fatal(err)
		}
		answer, err := os.ReadFile(filepath.Join(dir, c.name+".resp.json"))
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(answer)
		}))
		one := func(on bool) time.Duration {
			ctx := context.Background()
			if on {
				call := callarchive.NewCall("guard-verdict")
				call.Scopes, call.Sensitivity = []string{"arch-m1"}, "internal"
				ctx = callarchive.WithCall(ctx, call)
			}
			start := time.Now()
			hr, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewReader(req))
			resp, err := httpx.DoRetryOnce(srv.Client(), hr, req, httpx.WireOpenAIChat)
			if err != nil {
				t.Fatal(err)
			}
			var v map[string]any
			if err := json.NewDecoder(httpx.CapBody(resp.Body, httpx.MaxResponseBytes)).Decode(&v); err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			return time.Since(start)
		}
		for range 20 { // warm the connection and the decoder
			one(false)
			one(true)
		}
		f.settle(t)
		var off, on []time.Duration
		for i := range c.n {
			if i%4 == 0 || i%4 == 3 {
				off = append(off, one(false))
				on = append(on, one(true))
			} else {
				on = append(on, one(true))
				off = append(off, one(false))
			}
		}
		f.settle(t)
		srv.Close()
		pct := func(d []time.Duration, p float64) time.Duration {
			s := slices.Clone(d)
			slices.Sort(s)
			return s[int(p*float64(len(s)-1))]
		}
		var reqZ, respZ, stored, rows int64
		if err := f.pool.QueryRow(context.Background(), `SELECT coalesce(avg(octet_length(request_z)),0)::bigint, coalesce(avg(octet_length(response_z)),0)::bigint,
		    coalesce(avg(stored_bytes),0)::bigint, count(*) FROM context_call_archive WHERE response_bytes = $1`, len(answer)).Scan(&reqZ, &respZ, &stored, &rows); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: n=%d without p50 %s p99 %s | with p50 %s p99 %s | added p50 %s p99 %s",
			c.name, c.n, pct(off, .5), pct(off, .99), pct(on, .5), pct(on, .99),
			pct(on, .5)-pct(off, .5), pct(on, .99)-pct(off, .99))
		t.Logf("%s: row raw request %d B, answer %d B | stored request_z %d B, response_z %d B, stored_bytes %d (rows %d)",
			c.name, len(req), len(answer), reqZ, respZ, stored, rows)
	}
	t.Logf("stats %+v", f.rec.Stats())
}
