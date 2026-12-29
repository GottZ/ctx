//go:build integration

package export_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/callarchive/export"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestShowHeadersInTheirForms (#698 points 21 to 23): show reads every form
// the recorder writes into the header columns — a value kept as base64
// because JSON text cannot carry it, a head that was cut, the answer of a
// redirecting hop, a value the level left out — and prints names and lengths
// alone without -content, the bytes escaped with it.
func TestShowHeadersInTheirForms(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	const id = "00000000-0000-4000-8000-085caf053700" // has "caf", which is a value below
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (id, pipeline, scopes, sensitivity, header_level, headers_withheld, stored_bytes, request_headers, headers)
	  VALUES ($1, 'guard-verdict', ARRAY['private'], 'internal', 'no-credentials', ARRAY['Set-Cookie'], 0,
	    '[{"method":"POST","target":"/old","headers":[["X-Raw",{"base64":"Y2Fm6Q=="}]],
	       "answer":{"status":307,"headers":{"Location":["/new"],"Set-Cookie":null}}},
	      {"method":"POST","target":"/new","headers":[["Host","h:1"]],"head_cut":true}]'::jsonb,
	    '{"X-Mixed":[{"base64":"YQBi"},"plain"]}'::jsonb)`, id); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := export.Show(ctx, pool, &out, export.Options{}, export.ShowOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		"sent=POST:/old{X-Raw:4}->307{Location:4,Set-Cookie:withheld}|POST:/new{Host:3}(head cut)",
		"response_headers={X-Mixed:3,X-Mixed:5}",
	} {
		if !strings.Contains(out.String(), part) {
			t.Errorf("show misses %q:\n%s", part, out.String())
		}
	}
	// Anywhere in the line but in the row's id.
	if rest := strings.ReplaceAll(out.String(), id, ""); rest == out.String() || strings.Contains(rest, "plain") || strings.Contains(rest, "caf") {
		t.Errorf("show without -content prints a header value:\n%s", out.String())
	}
	out.Reset()
	if _, err := export.Show(ctx, pool, &out, export.Options{}, export.ShowOptions{Content: true}); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`sent[1] X-Raw: caf\xe9`, `sent[1] answer_header Location: /new`, `sent[1] answer_header Set-Cookie: <withheld>`,
		`response_header X-Mixed: a\x00b`, `response_header X-Mixed: plain`,
	} {
		if !strings.Contains(out.String(), line+"\n") {
			t.Errorf("show -content misses %q:\n%s", line, out.String())
		}
	}
}
