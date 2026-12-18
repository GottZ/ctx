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
	"strconv"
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
				call.HomeScope, call.HomeTenant = "arch-m1", a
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

// TestMeasureJanitorReads measures what one janitor run reads of the table
// (review F7 of #689): heap and TOAST blocks of the archive's chunks
// (pg_statio_all_tables, hits and reads) and the time, for the first run
// (every chunk) and a second one (the young chunk only), over rows of
// decide size spread over 30 daily chunks, retention 0. Skipped without
// CTX_ARCHIVE_MEASURE.
//
//	CTX_ARCHIVE_MEASURE=60000 go test -tags=integration ./internal/callarchive/record/ -run TestMeasureJanitorReads -count=1 -v
func TestMeasureJanitorReads(t *testing.T) {
	nStr := os.Getenv("CTX_ARCHIVE_MEASURE")
	if nStr == "" {
		t.Skip("CTX_ARCHIVE_MEASURE not set")
	}
	n, err := strconv.Atoi(nStr)
	if err != nil || n < 30 {
		t.Fatalf("CTX_ARCHIVE_MEASURE=%q: want a row count of at least 30", nStr)
	}
	f := newFixture(t, record.Options{})
	ctx := context.Background()
	a := f.tenant(t, "arch-mj", "arch-mj1")
	f.setPolicy(func(p *record.Policy) { p.Tenants = map[string]bool{a: true}; p.RetentionDays, p.MaxBytes = 0, 100<<30 })
	for d := range 30 {
		f.insertOld(t, time.Duration(d)*24*time.Hour+time.Hour, n/30, 2200, "arch-mj1")
	}
	if _, err := f.pool.Exec(ctx, `ANALYZE context_call_archive`); err != nil {
		t.Fatal(err)
	}
	blocks := func() int64 {
		var b int64
		if err := f.pool.QueryRow(ctx, `SELECT coalesce(sum(coalesce(s.heap_blks_read,0)+coalesce(s.heap_blks_hit,0)+coalesce(s.toast_blks_read,0)+coalesce(s.toast_blks_hit,0)),0)::bigint
		  FROM timescaledb_information.chunks c JOIN pg_statio_all_tables s ON s.schemaname = c.chunk_schema AND s.relname = c.chunk_name
		 WHERE c.hypertable_name = 'context_call_archive'`).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	run := func(label string) {
		time.Sleep(1500 * time.Millisecond) // let the statistics of the last statements flush
		before := blocks()
		start := time.Now()
		if err := f.rec.Janitor(ctx); err != nil {
			t.Fatal(err)
		}
		took := time.Since(start)
		time.Sleep(1500 * time.Millisecond)
		s := f.rec.Stats()
		t.Logf("%s: %d of %d chunks read, %d blocks (%.1f MB at 8 KiB), %s, bytes %d", label, s.ChunksRead, s.Chunks,
			blocks()-before, float64(blocks()-before)*8192/1e6, took.Round(time.Millisecond), s.Bytes)
	}
	run("first run")
	run("second run")
}
